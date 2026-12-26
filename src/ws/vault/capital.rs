//! The vault's capital cycle beside the operator session: deposit windows, equity, withdrawals,
//! deposits, finalization and the closing fallback, one chain step per pass.

use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use solana_account::Account;
use solana_instruction::{AccountMeta, Instruction};
use solana_pubkey::Pubkey;
use solana_signature::Signature;
use solana_signer::{Signer, SignerError};

use super::VaultProjectionReceiver;
use crate::chain::vault::{
    CapitalAction, CapitalStep, PriceBrick, PriceRoute, VAULT_CAPITAL_BATCH_USERS, VaultAccount,
    VaultChainError, VaultManager, VaultSafety, WindowPolicy, WindowTracker, next_action,
    plan_withdrawals, pyth_price_feed_account, vault_capital_batch_compute_units,
};
use crate::chain::{ChainClient, ChainError, SendOptions};
use crate::orders::SignerLike;
use crate::ws::managed::ManagedReceiveError;

/// A pass runs on every vault projection step, and at least this often for the time windows.
const IDLE_PASS: Duration = Duration::from_secs(10);

/// Runs the vault's capital cycle with the operator key, which needs `PROCESS_CAPITAL` and
/// `SET_DEPOSIT_WINDOW` (or is the governance key) and pays the fees. See
/// [`super::VaultOperatorConfig::with_capital_cycle`].
#[derive(Clone)]
pub struct CapitalCycle {
    chain: Arc<ChainClient>,
    policy: WindowPolicy,
    price_shards: Vec<u16>,
}

impl CapitalCycle {
    #[must_use]
    pub fn new(chain: ChainClient, policy: WindowPolicy) -> Self {
        Self {
            chain: Arc::new(chain),
            policy,
            price_shards: vec![0, 1],
        }
    }

    /// The Pyth push-oracle shards to price equity from, in order of preference; the default is
    /// `[0, 1]`. Each mint is priced on the first shard whose feeds exist and are recent enough
    /// for its price route, or on the last shard if none is.
    #[must_use]
    pub fn with_price_shards(mut self, shards: impl Into<Vec<u16>>) -> Self {
        self.price_shards = shards.into();
        self
    }

    pub(super) fn spawn(
        self,
        vault: Pubkey,
        operator: Arc<dyn SignerLike + Send + Sync>,
        mut projections: VaultProjectionReceiver,
    ) {
        let crank = Crank::new(self, vault, operator);
        tokio::spawn(async move {
            let mut window = WindowTracker::default();
            loop {
                match crank.pass(&mut window).await {
                    Ok(Some(action)) => tracing::info!(%vault, ?action, "capital action sent"),
                    Ok(None) => {}
                    Err(error) => tracing::warn!(%vault, %error, "capital pass failed"),
                }
                if let Ok(Err(ManagedReceiveError::Closed)) =
                    tokio::time::timeout(IDLE_PASS, projections.recv()).await
                {
                    break;
                }
            }
        });
    }
}

#[derive(Debug, thiserror::Error)]
pub enum CapitalCycleError {
    #[error(transparent)]
    Chain(#[from] ChainError),
    #[error(transparent)]
    Vault(#[from] VaultChainError),
    #[error("share mint supply is not a u64: {0}")]
    Supply(#[from] std::num::ParseIntError),
    #[error("system clock is before the Unix epoch")]
    Clock,
}

pub(super) struct Crank {
    chain: Arc<ChainClient>,
    policy: WindowPolicy,
    price_shards: Vec<u16>,
    vault: Pubkey,
    key: OperatorKey,
}

impl Crank {
    pub(super) fn new(
        cycle: CapitalCycle,
        vault: Pubkey,
        operator: Arc<dyn SignerLike + Send + Sync>,
    ) -> Self {
        Self {
            chain: cycle.chain,
            policy: cycle.policy,
            price_shards: cycle.price_shards,
            vault,
            key: OperatorKey(operator),
        }
    }

    /// Sends at most one action, decided on a fresh read of the vault account.
    pub(super) async fn pass(
        &self,
        window: &mut WindowTracker,
    ) -> Result<Option<CapitalAction>, CapitalCycleError> {
        let program = self.chain.program_id();
        let vault =
            VaultAccount::from_account(&self.chain.fetch_account(&self.vault).await?, &program)?;
        let clock = window.observe(vault.accepting_deposits, Instant::now());
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map_err(|_| CapitalCycleError::Clock)?
            .as_secs();
        let Some(action) = next_action(&vault, clock, self.policy, now) else {
            return Ok(None);
        };
        let manager = VaultManager::from_vault(program, self.key.pubkey(), &vault)?;
        match action {
            CapitalAction::Step(CapitalStep::CloseDeposits) => {
                self.send(manager.set_accepting_deposits(false), None)
                    .await?;
            }
            CapitalAction::Step(CapitalStep::OpenDeposits) => {
                self.send(manager.set_accepting_deposits(true), None)
                    .await?;
            }
            CapitalAction::Step(CapitalStep::ComputeEquity) => {
                let prices = self.prices(&manager, now).await?;
                self.send(manager.process_equity(&prices), None).await?;
            }
            CapitalAction::Step(CapitalStep::ProcessDeposits) => {
                let requests = self.chain.pending_capital_requests(&self.vault).await?;
                let users: Vec<Pubkey> = requests.deposits.iter().map(|(user, _)| *user).collect();
                for batch in users.chunks(VAULT_CAPITAL_BATCH_USERS) {
                    let units = vault_capital_batch_compute_units(manager.deposit_batch_shape(
                        batch,
                        batch.len(),
                        batch.len(),
                    ));
                    self.send(manager.process_deposits(batch)?, Some(units))
                        .await?;
                }
            }
            CapitalAction::Step(CapitalStep::ProcessWithdrawals) => {
                let requests = self.chain.pending_capital_requests(&self.vault).await?;
                let supply = self
                    .chain
                    .rpc()
                    .get_token_supply(&vault.share_mint)
                    .await
                    .map_err(ChainError::from)?
                    .amount
                    .parse()?;
                let plan = plan_withdrawals(&requests.withdrawals, supply);
                for batch in plan.partial.chunks(VAULT_CAPITAL_BATCH_USERS) {
                    let units = vault_capital_batch_compute_units(manager.withdrawal_batch_shape(
                        batch,
                        batch.len(),
                        batch.len(),
                    ));
                    self.send(manager.process_withdrawals(batch)?, Some(units))
                        .await?;
                }
                if let Some(user) = plan.final_user
                    && (vault.pending_deposit_count == 0
                        || vault.safety == VaultSafety::WithdrawOnly)
                {
                    self.send(manager.process_final_withdrawal(user), None)
                        .await?;
                }
            }
            CapitalAction::Step(CapitalStep::FinalizeCycle) => {
                self.send(manager.finalize_cycle(), None).await?;
            }
            CapitalAction::FinalizeShutdown => {
                let prices = self.prices(&manager, now).await?;
                self.send(manager.finalize_shutdown(&prices), None).await?;
            }
        }
        Ok(Some(action))
    }

    async fn prices(
        &self,
        manager: &VaultManager,
        now: u64,
    ) -> Result<Vec<AccountMeta>, CapitalCycleError> {
        let program = self.chain.program_id();
        let route = async |address| -> Result<PriceRoute, CapitalCycleError> {
            Ok(PriceRoute::from_account(
                &self.chain.fetch_account(&address).await?,
                &program,
            )?)
        };
        let main = route(manager.addresses.main_price_route).await?;
        let second = route(manager.addresses.second_price_route).await?;
        let feeds: Vec<Pubkey> = [&main, &second]
            .into_iter()
            .flat_map(|route| self.price_shards.iter().map(move |shard| (route, *shard)))
            .flat_map(|(route, shard)| pyth_feeds(route, shard))
            .map(|(feed, _)| feed)
            .collect();
        let found = self.chain.fetch_accounts(&feeds).await?;
        let published = feeds
            .into_iter()
            .zip(found)
            .filter_map(|(feed, account)| Some((feed, publish_time(&account?)?)))
            .collect();
        Ok(price_section(
            manager,
            [&main, &second],
            &self.price_shards,
            &published,
            now,
        )?)
    }

    async fn send(
        &self,
        instruction: Instruction,
        compute_unit_limit: Option<u32>,
    ) -> Result<Signature, CapitalCycleError> {
        Ok(self
            .chain
            .send_instructions_with_options(
                vec![instruction],
                &self.key,
                &[],
                SendOptions { compute_unit_limit },
            )
            .await?)
    }
}

/// The Pyth feeds of `route` on `shard`, each with the oldest age the route accepts.
fn pyth_feeds(route: &PriceRoute, shard: u16) -> impl Iterator<Item = (Pubkey, u64)> {
    route.bricks.iter().filter_map(move |brick| match brick {
        PriceBrick::Pyth(pyth) => Some((
            pyth_price_feed_account(&pyth.feed_id, shard),
            u64::from(pyth.max_age_secs),
        )),
        _ => None,
    })
}

/// `publish_time` of a Pyth `PriceUpdateV2`.
fn publish_time(feed: &Account) -> Option<u64> {
    let bytes = feed.data.get(93..101)?.try_into().ok()?;
    u64::try_from(i64::from_le_bytes(bytes)).ok()
}

fn price_section(
    manager: &VaultManager,
    routes: [&PriceRoute; 2],
    shards: &[u16],
    published: &BTreeMap<Pubkey, u64>,
    now: u64,
) -> Result<Vec<AccountMeta>, VaultChainError> {
    let last = shards.last().ok_or(VaultChainError::InvalidInput(
        "price shards must not be empty",
    ))?;
    let [main, second] = routes.map(|route| {
        let is_fresh = |shard: &&u16| {
            pyth_feeds(route, **shard).all(|(feed, max_age)| {
                published
                    .get(&feed)
                    .is_some_and(|at| now.saturating_sub(*at) <= max_age)
            })
        };
        (route, *shards.iter().find(is_fresh).unwrap_or(last))
    });
    manager.price_section_on(main, second)
}

struct OperatorKey(Arc<dyn SignerLike + Send + Sync>);

impl Signer for OperatorKey {
    fn try_pubkey(&self) -> Result<Pubkey, SignerError> {
        Ok(Pubkey::new_from_array(self.0.pubkey_bytes()))
    }

    fn try_sign_message(&self, message: &[u8]) -> Result<Signature, SignerError> {
        Ok(Signature::from(self.0.sign_message(message)))
    }

    fn is_interactive(&self) -> bool {
        false
    }
}

#[cfg(test)]
#[path = "capital_tests.rs"]
mod tests;
