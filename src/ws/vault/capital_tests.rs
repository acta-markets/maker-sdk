use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use serde_json::{Value, json};
use solana_account::Account;
use solana_pubkey::Pubkey;

use super::{CapitalCycle, Crank, price_section};
use crate::chain::ChainClient;
use crate::chain::vault::{
    CapitalAction, CapitalStep, PriceRoute, VaultAccount, VaultManager, VaultRequest, WindowPolicy,
    WindowTracker, pyth_price_feed_account,
};
use crate::orders::{BytesSigner, SignerLike};

const PROGRAM: Pubkey = Pubkey::new_from_array(crate::ACTA_PROGRAM_ID);

const POLICY: WindowPolicy = WindowPolicy {
    reopen: true,
    deposit_window: Duration::ZERO,
    trading_window: Duration::from_secs(600),
};

fn account(data: Vec<u8>) -> Account {
    Account {
        lamports: 1,
        data,
        owner: PROGRAM,
        executable: false,
        rent_epoch: 0,
    }
}

/// A route of `mint` over Pyth feeds, each at most a minute old.
fn price_route(mint: u8, feeds: &[u8]) -> Vec<u8> {
    let mut data = vec![0; PriceRoute::LEN];
    data[..4].copy_from_slice(&[15, 1, 255, u8::try_from(feeds.len()).unwrap()]);
    data[4..6].copy_from_slice(&u16::try_from(feeds.len() * 41).unwrap().to_le_bytes());
    data[8..40].fill(mint);
    for (brick, feed) in data[48..].chunks_mut(41).zip(feeds) {
        brick[1..33].fill(*feed);
        brick[33..37].copy_from_slice(&60_u32.to_le_bytes());
    }
    data
}

fn price_feed(published: u64) -> Account {
    let mut data = vec![0; 134];
    data[93..101].copy_from_slice(&published.to_le_bytes());
    account(data)
}

fn open_vault() -> Vec<u8> {
    let mut data = vec![0; VaultAccount::LEN];
    data[..2].copy_from_slice(&[9, 1]);
    data[12..16].copy_from_slice(&2u32.to_le_bytes());
    data[16..48].copy_from_slice(&[7; 32]);
    data[144..176].copy_from_slice(&[8; 32]);
    data[176..208].copy_from_slice(&[1; 32]);
    data[208..240].copy_from_slice(&[2; 32]);
    data[240..272].copy_from_slice(&[3; 32]);
    data
}

#[tokio::test]
async fn a_pass_closes_an_expired_deposit_window_signed_by_the_operator() {
    let mut pending = open_vault();
    pending[320..324].copy_from_slice(&3u32.to_le_bytes());
    pending[324..328].copy_from_slice(&1u32.to_le_bytes());
    for data in [open_vault(), pending] {
        closes_deposits(data).await;
    }
}

/// The ledger holds no price routes: closing the window never reads them.
async fn closes_deposits(data: Vec<u8>) {
    let operator: Arc<dyn SignerLike + Send + Sync> = Arc::new(BytesSigner::from_secret([5; 32]));
    let operator_key = Pubkey::new_from_array(operator.pubkey_bytes());
    let manager =
        VaultManager::from_vault(PROGRAM, operator_key, &VaultAccount::parse(&data).unwrap())
            .unwrap();
    let vault = manager.addresses.vault;
    let (chain, sent) = ChainClient::with_ledger(PROGRAM, [(vault, account(data))]);
    let crank = Crank::new(
        CapitalCycle::new(chain, POLICY),
        vault,
        Arc::clone(&operator),
    );

    let action = crank.pass(&mut WindowTracker::default()).await.unwrap();

    assert_eq!(
        action,
        Some(CapitalAction::Step(CapitalStep::CloseDeposits))
    );
    let sent = sent.lock().unwrap();
    assert_eq!(sent.len(), 1);
    let (signature, message) = (&sent[0][1..65], &sent[0][65..]);
    assert_eq!(sent[0][0], 1);
    let key = ed25519_dalek::VerifyingKey::from_bytes(&operator.pubkey_bytes()).unwrap();
    let signature = ed25519_dalek::Signature::from_slice(signature).unwrap();
    assert!(key.verify_strict(message, &signature).is_ok());
    assert_eq!(&message[4..36], operator_key.as_ref());
    let expected = manager.set_accepting_deposits(false);
    let contains = |needle: &[u8]| message.windows(needle.len()).any(|w| w == needle);
    assert!(contains(expected.program_id.as_ref()) && contains(&expected.data));
}

#[tokio::test]
async fn equity_reads_each_leg_on_the_first_shard_with_fresh_feeds() {
    let operator: Arc<dyn SignerLike + Send + Sync> = Arc::new(BytesSigner::from_secret([5; 32]));
    let mut data = open_vault();
    data[3] = 3;
    data[12] = 0;
    let manager = VaultManager::from_vault(
        PROGRAM,
        Pubkey::new_from_array(operator.pubkey_bytes()),
        &VaultAccount::parse(&data).unwrap(),
    )
    .unwrap();
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_secs();
    let feed = |id: u8, shard| pyth_price_feed_account(&[id; 32], shard);
    let a = &manager.addresses;
    let (chain, sent) = ChainClient::with_ledger(
        PROGRAM,
        [
            (a.vault, account(data)),
            (a.main_price_route, account(price_route(1, &[6]))),
            (a.second_price_route, account(price_route(2, &[7]))),
            (feed(6, 0), price_feed(now - 600)),
            (feed(6, 1), price_feed(now)),
            (feed(7, 0), price_feed(now)),
            (feed(7, 1), price_feed(now)),
        ],
    );
    let crank = Crank::new(CapitalCycle::new(chain, POLICY), a.vault, operator);

    crank.pass(&mut WindowTracker::default()).await.unwrap();

    let sent = sent.lock().unwrap();
    let priced = |key: Pubkey| sent[0].windows(32).any(|w| w == key.as_ref());
    assert!(priced(feed(6, 1)) && priced(feed(7, 0)));
    assert!(!priced(feed(6, 0)) && !priced(feed(7, 1)));
}

/// The shard of each leg, on feeds of known publish times.
#[test]
fn price_shards_match_the_shared_vectors() {
    const NOW: u64 = 1_800_000_000;
    let vault = VaultAccount::parse(&open_vault()).unwrap();
    let manager = VaultManager::from_vault(PROGRAM, PROGRAM, &vault).unwrap();
    let routes = [price_route(1, &[6, 8]), price_route(2, &[7])];
    let [main, second] = [0, 1].map(|leg: usize| PriceRoute::parse(&routes[leg]).unwrap());
    let feed = |id: u8, shard| pyth_price_feed_account(&[id; 32], shard);
    // Name, shards, (feed, shard, age), then the shard of each leg.
    type Row = (
        &'static str,
        &'static [u16],
        &'static [(u8, u16, u64)],
        [u16; 2],
    );
    let rows: [Row; 8] = [
        (
            "fresh_on_the_first",
            &[0, 1],
            &[
                (6, 0, 0),
                (8, 0, 9),
                (7, 0, 60),
                (6, 1, 0),
                (8, 1, 0),
                (7, 1, 0),
            ],
            [0, 0],
        ),
        (
            "second_leg_past_the_oldest_age",
            &[0, 1],
            &[(6, 0, 60), (8, 0, 60), (7, 0, 61), (7, 1, 60)],
            [0, 1],
        ),
        (
            "one_feed_of_the_main_leg_is_stale",
            &[0, 1],
            &[(6, 0, 0), (8, 0, 600), (6, 1, 5), (8, 1, 5), (7, 0, 0)],
            [1, 0],
        ),
        (
            "feeds_missing_on_the_first",
            &[0, 1],
            &[(6, 1, 0), (8, 1, 0), (7, 1, 0)],
            [1, 1],
        ),
        (
            "stale_everywhere_takes_the_last",
            &[0, 1],
            &[
                (6, 0, 61),
                (8, 0, 61),
                (7, 0, 61),
                (6, 1, 900),
                (8, 1, 900),
                (7, 1, 900),
            ],
            [1, 1],
        ),
        ("no_feed_takes_the_last", &[0, 1, 5], &[], [5, 5]),
        (
            "the_order_is_the_preference",
            &[1, 0],
            &[
                (6, 0, 0),
                (8, 0, 0),
                (7, 0, 0),
                (6, 1, 30),
                (8, 1, 30),
                (7, 1, 30),
            ],
            [1, 1],
        ),
        (
            "one_shard",
            &[1],
            &[(6, 0, 0), (8, 0, 0), (7, 0, 0)],
            [1, 1],
        ),
    ];
    let cases: Value = rows
        .into_iter()
        .map(|(name, shards, feeds, [main_shard, second_shard])| {
            let published: BTreeMap<_, _> = feeds
                .iter()
                .map(|(id, shard, age)| (feed(*id, *shard), NOW - age))
                .collect();
            let section =
                price_section(&manager, [&main, &second], shards, &published, NOW).unwrap();
            let expected = manager
                .price_section_on((&main, main_shard), (&second, second_shard))
                .unwrap();
            assert_eq!(section, expected, "{name}");
            json!({
                "name": name,
                "shards": shards,
                "feeds": published
                    .iter()
                    .map(|(feed, at)| json!({"pubkey": feed.to_string(), "publish_time": at}))
                    .collect::<Value>(),
                "price_accounts": section
                    .iter()
                    .map(|meta| meta.pubkey.to_string())
                    .collect::<Vec<_>>(),
            })
        })
        .collect();
    assert!(price_section(&manager, [&main, &second], &[], &BTreeMap::new(), NOW).is_err());
    let vectors = json!({
        "now": NOW,
        "main_route": hex::encode(&routes[0]),
        "second_route": hex::encode(&routes[1]),
        "cases": cases,
    });
    crate::vectors_tests::check("vault_price_shards.json", &vectors);
}

/// The instructions of a single-signer legacy or v0 transaction without lookup tables.
fn instructions(transaction: &[u8]) -> Value {
    let mut at = 65;
    let mut take = |len: usize| {
        at += len;
        &transaction[at - len..at]
    };
    if transaction[65] & 0x80 != 0 {
        let _ = take(1);
    }
    let _ = take(3);
    let count = usize::from(take(1)[0]);
    let keys: Vec<String> = (0..count)
        .map(|_| Pubkey::try_from(take(32)).unwrap().to_string())
        .collect();
    let _ = take(32);
    (0..take(1)[0])
        .map(|_| {
            let program = usize::from(take(1)[0]);
            let accounts = usize::from(take(1)[0]);
            let accounts = take(accounts).iter().map(|key| &keys[usize::from(*key)]);
            let accounts = accounts.collect::<Vec<_>>();
            let data = usize::from(take(1)[0]);
            json!({
                "program_id": keys[program],
                "accounts": accounts,
                "data": hex::encode(take(data)),
            })
        })
        .collect()
}

/// Whole passes: the transactions one step sends for a vault and its queues.
#[tokio::test]
async fn capital_passes_match_the_shared_vectors() {
    const OPERATOR: [u8; 32] = [5; 32];
    let state = |phase, safety, flags, deposits, withdrawals| {
        let mut data = open_vault();
        data[3] = phase;
        data[4] = safety;
        data[12] = flags;
        data[320] = deposits;
        data[324] = withdrawals;
        data
    };
    let four: &[(u8, u64)] = &[(61, 10), (62, 40), (63, 10), (64, 10)];
    let one: &[(u8, u64)] = &[(61, 100)];
    let rows = [
        (
            "deposits_in_two_batches",
            state(3, 0, 1, 4, 0),
            four,
            &[][..],
        ),
        (
            "withdrawals_in_two_batches",
            state(3, 0, 1, 0, 4),
            &[],
            four,
        ),
        ("the_last_holder", state(3, 0, 1, 0, 1), &[], one),
        (
            "the_last_holder_waits_for_deposits",
            state(3, 0, 1, 1, 1),
            &[(65, 7)],
            one,
        ),
        (
            "the_last_holder_of_a_withdraw_only_vault",
            state(0, 3, 0, 1, 1),
            &[(65, 7)],
            one,
        ),
    ];
    let mut vectors = Vec::new();
    for (name, data, deposits, withdrawals) in rows {
        let operator: Arc<dyn SignerLike + Send + Sync> =
            Arc::new(BytesSigner::from_secret(OPERATOR));
        let parsed = VaultAccount::parse(&data).unwrap();
        let vault = VaultManager::from_vault(PROGRAM, PROGRAM, &parsed)
            .unwrap()
            .addresses
            .vault;
        let mut mint = vec![0; 82];
        mint[36..44].copy_from_slice(&100_u64.to_le_bytes());
        let mut accounts = vec![
            (vault, account(data.clone())),
            (parsed.share_mint, account(mint)),
        ];
        for (kind, queue) in [(12, deposits), (13, withdrawals)] {
            for (user, amount) in queue {
                let mut request = vec![0; VaultRequest::LEN];
                request[..2].copy_from_slice(&[kind, 1]);
                request[8..40].fill(*user);
                request[40..72].copy_from_slice(vault.as_ref());
                request[72..80].copy_from_slice(&amount.to_le_bytes());
                accounts.push((Pubkey::new_from_array([user + kind; 32]), account(request)));
            }
        }
        let (chain, sent) = ChainClient::with_ledger(PROGRAM, accounts);
        let crank = Crank::new(CapitalCycle::new(chain, POLICY), vault, operator);
        let _ = crank.pass(&mut WindowTracker::default()).await.unwrap();
        let queue = |requests: &[(u8, u64)]| -> Value {
            requests
                .iter()
                .map(|(user, amount)| {
                    let user = Pubkey::new_from_array([*user; 32]).to_string();
                    json!({"user": user, "amount": amount})
                })
                .collect()
        };
        vectors.push(json!({
            "name": name,
            "operator_seed": hex::encode(OPERATOR),
            "vault": hex::encode(&data),
            "share_supply": 100,
            "deposits": queue(deposits),
            "withdrawals": queue(withdrawals),
            "transactions": sent
                .lock()
                .unwrap()
                .iter()
                .map(|transaction| instructions(transaction))
                .collect::<Value>(),
        }));
    }
    crate::vectors_tests::check("vault_capital_passes.json", &json!(vectors));
}
