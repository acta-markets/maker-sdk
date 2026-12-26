#![cfg(feature = "chain")]
//! Instruction vectors shared with the Python and Go SDKs. `UPDATE_VECTORS=1` rewrites them.

use acta_maker_sdk::ACTA_PROGRAM_ID;
use acta_maker_sdk::chain::ix::{
    FundPositionIxArgs, MakerDepositIxArgs, MakerWithdrawIxArgs, UpdateQuoteSigningIxArgs,
    build_fund_position_ixs, build_maker_deposit_ixs, build_maker_withdraw_ixs,
    build_update_quote_signing_ixs, build_withdraw_position_funds_ixs,
};
use acta_maker_sdk::chain::wsol::build_maker_deposit_native_sol_ixs;
use acta_maker_sdk::terms::PositionType;
use serde_json::{Value, json};
use solana_instruction::Instruction;
use solana_pubkey::Pubkey;

const TOKEN: Pubkey = solana_pubkey::pubkey!("TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA");
const TOKEN_2022: Pubkey = solana_pubkey::pubkey!("TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb");

fn wire(ixs: &[Instruction]) -> Value {
    ixs.iter()
        .map(|ix| {
            json!({
                "program_id": ix.program_id.to_string(),
                "data": hex::encode(&ix.data),
                "accounts": ix.accounts.iter().map(|account| json!({
                    "pubkey": account.pubkey.to_string(),
                    "signer": account.is_signer,
                    "writable": account.is_writable,
                })).collect::<Value>(),
            })
        })
        .collect()
}

#[test]
fn maker_instructions_match_the_shared_vectors() {
    let program = Pubkey::new_from_array(ACTA_PROGRAM_ID);
    let key = |seed: u8| Pubkey::new_from_array([seed; 32]);
    let (owner, payer, underlying, quote, position, market) =
        (key(1), key(2), key(3), key(4), key(5), key(6));
    let fund = |position_type| FundPositionIxArgs {
        holder: owner,
        position_pda: position,
        market_pda: market,
        position_type,
        underlying_mint: underlying,
        quote_mint: quote,
        underlying_token_program_id: TOKEN_2022,
        quote_token_program_id: TOKEN,
        create_atas: true,
    };
    let deposit = MakerDepositIxArgs {
        maker_owner: owner,
        amount: 1_000_000,
        premium_mint: quote,
        token_program: TOKEN,
        create_atas: true,
    };
    let withdraw = MakerWithdrawIxArgs {
        maker_owner: owner,
        amount: 1_000_000,
        premium_mint: quote,
        token_program: TOKEN,
        create_atas: true,
    };
    let signing = UpdateQuoteSigningIxArgs {
        maker_owner: owner,
        new_quote_signing: key(7),
    };
    let (call, put) = (
        fund(PositionType::CoveredCall),
        fund(PositionType::CashSecuredPut),
    );
    let vectors = json!({
        "maker_deposit": wire(&build_maker_deposit_ixs(&program, &deposit, payer).unwrap()),
        "maker_deposit_sol": wire(
            &build_maker_deposit_native_sol_ixs(&program, owner, payer, 1_000_000).unwrap()
        ),
        "maker_withdraw": wire(&build_maker_withdraw_ixs(&program, &withdraw, payer).unwrap()),
        "update_quote_signing_key": wire(&build_update_quote_signing_ixs(&program, &signing)),
        "fund_call": wire(&build_fund_position_ixs(&program, &call, payer).unwrap()),
        "fund_put": wire(&build_fund_position_ixs(&program, &put, payer).unwrap()),
        "withdraw_call": wire(&build_withdraw_position_funds_ixs(&program, &call, payer).unwrap()),
        "withdraw_put": wire(&build_withdraw_position_funds_ixs(&program, &put, payer).unwrap()),
    });
    check("maker_ix_vectors.json", &vectors);
}

fn check(name: &str, vectors: &Value) {
    let path = format!("{}/tests/fixtures/{name}", env!("CARGO_MANIFEST_DIR"));
    if std::env::var_os("UPDATE_VECTORS").is_some() {
        std::fs::write(&path, serde_json::to_string_pretty(vectors).unwrap() + "\n").unwrap();
    }
    let stored: Value = serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
    assert_eq!(&stored, vectors);
}

#[cfg(feature = "vault")]
#[test]
fn vault_opens_match_the_shared_vectors() {
    use acta_maker_sdk::chain::vault::{VaultManager, VaultManagerArgs, VaultTradeTerms};
    use acta_maker_sdk::terms::{SignedPrice, Terms};

    let key = |seed: u8| Pubkey::new_from_array([seed; 32]);
    let manager = |seed: u8, main: Pubkey, second: Pubkey| {
        VaultManager::new(VaultManagerArgs {
            program_id: Pubkey::new_from_array(ACTA_PROGRAM_ID),
            vault_id: [seed; 32],
            actor: key(seed + 1),
            delegate_authority: key(seed + 1),
            main_mint: main,
            second_mint: second,
            share_mint: key(seed + 2),
            main_token_program: if main == key(3) { TOKEN_2022 } else { TOKEN },
            second_token_program: if second == key(3) { TOKEN_2022 } else { TOKEN },
            second_leg_generation: 0,
        })
        .unwrap()
    };
    let (keeper, maker) = (key(1), key(2));
    let vault = manager(20, key(3), key(4));
    let other = manager(30, key(4), key(3));
    let leg = |kind, strike: u64, ratio| json!({"kind": kind, "strike": strike.to_string(), "ratio": ratio});
    let unit = 1_000_000_000_u64;
    let packages = [
        (
            "sell_call",
            "physical",
            vec![leg("call", 100 * unit, -1)],
            -5,
        ),
        ("buy_put", "physical", vec![leg("put", 80 * unit, 1)], 5),
        (
            "sell_spread",
            "cash",
            vec![leg("call", 100 * unit, -1), leg("call", 120 * unit, 1)],
            -5,
        ),
        (
            "buy_spread",
            "cash",
            vec![leg("put", 80 * unit, -1), leg("put", 100 * unit, 1)],
            5,
        ),
        (
            "sell_collar",
            "physical",
            vec![leg("put", 80 * unit, 1), leg("call", 120 * unit, -1)],
            -5,
        ),
        (
            "buy_collar",
            "physical",
            vec![leg("put", 80 * unit, -1), leg("call", 120 * unit, 1)],
            5,
        ),
        (
            "paying_seller",
            "physical",
            vec![leg("put", 80 * unit, 1), leg("call", 120 * unit, -1)],
            5,
        ),
    ];
    let vectors: Value = packages
        .into_iter()
        .map(|(name, settlement, legs, price)| {
            let wire = json!({"settlement": settlement, "legs": legs});
            let terms: Terms = serde_json::from_value(wire.clone()).unwrap();
            let price: i64 = price * 1_000_000_000;
            let signed: SignedPrice = serde_json::from_value(json!(price.to_string())).unwrap();
            let open = terms.open(signed).unwrap();
            let trade = VaultTradeTerms {
                underlying_mint: key(3),
                quote_mint: key(4),
                expiry_ts: 2_000_000_000,
                terms: open.chain,
                taker_is_holder: open.taker_is_holder,
                quantity: 2_000_000,
                price: open.price,
                valid_until: 1_900_000_000,
                nonce: 77,
            };
            let (with_maker, with_vault) = if open.taker_is_holder {
                (
                    vault.open_position_from_maker(keeper, maker, &trade),
                    vault.open_position_from_vault(keeper, &other, &trade),
                )
            } else {
                (
                    vault.open_position_as_writer(keeper, maker, &trade),
                    vault.open_position_with_vault_holder(keeper, &other, &trade),
                )
            };
            json!({
                "name": name,
                "terms": wire,
                "price": price.to_string(),
                "with_maker": wire_open(&with_maker.unwrap()),
                "with_vault": wire_open(&with_vault.unwrap()),
            })
        })
        .collect();
    check("vault_open_vectors.json", &vectors);
}

#[cfg(feature = "vault")]
fn wire_open(open: &acta_maker_sdk::chain::vault::VaultOpenPosition) -> Value {
    json!({
        "order_id": hex::encode(open.order_id),
        "instruction": wire(std::slice::from_ref(&open.instruction))[0],
    })
}

#[cfg(feature = "vault")]
#[test]
fn vault_capital_matches_the_shared_vectors() {
    use acta_maker_sdk::chain::vault::{
        VaultManager, VaultManagerArgs, plan_withdrawals, vault_capital_batch_compute_units,
    };
    use solana_instruction::AccountMeta;

    let key = |seed: u8| Pubkey::new_from_array([seed; 32]);
    let manager = |main_token_program| {
        VaultManager::new(VaultManagerArgs {
            program_id: Pubkey::new_from_array(ACTA_PROGRAM_ID),
            vault_id: [20; 32],
            actor: key(21),
            delegate_authority: key(21),
            main_mint: key(3),
            second_mint: key(4),
            share_mint: key(22),
            main_token_program,
            second_token_program: TOKEN,
            second_leg_generation: 0,
        })
        .unwrap()
    };
    let users = [key(41), key(42), key(43)];
    let prices = [key(50), key(51)].map(|route| AccountMeta::new_readonly(route, false));
    let batches: Value = [TOKEN, TOKEN_2022]
        .into_iter()
        .flat_map(|program| (1..=users.len()).map(move |count| (program, count)))
        .map(|(program, count)| {
            let vault = manager(program);
            let users = &users[..count];
            json!({
                "main_token_program": program.to_string(),
                "users": users.iter().map(ToString::to_string).collect::<Vec<_>>(),
                "deposits": wire(&[vault.process_deposits(users).unwrap()])[0],
                "deposit_units": vault_capital_batch_compute_units(
                    vault.deposit_batch_shape(users, count, count)
                ),
                "withdrawals": wire(&[vault.process_withdrawals(users).unwrap()])[0],
                "withdrawal_units": vault_capital_batch_compute_units(
                    vault.withdrawal_batch_shape(users, count, count)
                ),
            })
        })
        .collect();
    let vault = manager(TOKEN_2022);
    let plans: Value = [
        (vec![], 100),
        (vec![(1, 100)], 100),
        (vec![(1, 40)], 100),
        (vec![(1, 40), (2, 60)], 100),
        (vec![(1, 40), (2, 40), (3, 20)], 100),
        (vec![(1, 40), (2, 30)], 100),
        (vec![(1, u64::MAX), (2, 5)], 100),
    ]
    .into_iter()
    .map(|(requests, supply): (Vec<(u8, u64)>, u64)| {
        let queued: Vec<_> = requests
            .iter()
            .map(|(user, shares)| (key(*user), *shares))
            .collect();
        let plan = plan_withdrawals(&queued, supply);
        json!({
            "requests": requests,
            "supply": supply,
            "partial": plan.partial.iter().map(|user| user.to_bytes()[0]).collect::<Vec<_>>(),
            "final": plan.final_user.map(|user| user.to_bytes()[0]),
        })
    })
    .collect();
    let vectors = json!({
        "open_deposits": wire(&[vault.set_accepting_deposits(true)])[0],
        "close_deposits": wire(&[vault.set_accepting_deposits(false)])[0],
        "process_equity": wire(&[vault.process_equity(&prices)])[0],
        "finalize_shutdown": wire(&[vault.finalize_shutdown(&prices)])[0],
        "final_withdrawal": wire(&[vault.process_final_withdrawal(users[0])])[0],
        "finalize_cycle": wire(&[vault.finalize_cycle()])[0],
        "batches": batches,
        "withdrawal_plans": plans,
        "actions": capital_actions(),
        "window_timeline": window_timeline(),
    });
    check("vault_capital_vectors.json", &vectors);
}

/// One letter per state, each axis inside the one before: safety, phase, equity priced, deposits
/// open, a queued deposit, a queued withdrawal, a staged amount, reopening, held for the whole
/// window, and the shutdown fallback (not closing, too early, due).
#[cfg(feature = "vault")]
fn capital_actions() -> String {
    use acta_maker_sdk::chain::vault::{
        CapitalAction, CapitalStep, VaultAccount, WindowClock, WindowPolicy, next_action,
    };
    use std::time::Duration;

    const NOW: u64 = 1_000;
    let mut actions = String::new();
    for safety in 0..5 {
        for phase in 0..4 {
            for bits in 0..128_u32 {
                let bit = |place: u32| bits >> (6 - place) & 1;
                for fallback in 0..3 {
                    let mut data = vec![0; VaultAccount::LEN];
                    data[..5].copy_from_slice(&[9, 1, 0, phase, safety]);
                    data[12] = u8::try_from(bit(0) | bit(1) << 1).unwrap();
                    data[320] = u8::try_from(bit(2)).unwrap();
                    data[324] = u8::try_from(bit(3)).unwrap();
                    data[488] = u8::try_from(bit(4)).unwrap();
                    data[408..416].copy_from_slice(&100_u64.to_le_bytes());
                    let started: u64 = [0, NOW - 99, NOW - 100][fallback];
                    data[432..440].copy_from_slice(&started.to_le_bytes());
                    let window = Duration::from_secs(10);
                    let held = Duration::from_secs(if bit(6) == 1 { 10 } else { 9 });
                    let open = bit(1) == 1;
                    let action = next_action(
                        &VaultAccount::parse(&data).unwrap(),
                        WindowClock {
                            open_for: open.then_some(held),
                            closed_for: (!open).then_some(held),
                        },
                        WindowPolicy {
                            reopen: bit(5) == 1,
                            deposit_window: window,
                            trading_window: window,
                        },
                        NOW,
                    );
                    actions.push(match action {
                        None => '-',
                        Some(CapitalAction::FinalizeShutdown) => 's',
                        Some(CapitalAction::Step(step)) => match step {
                            CapitalStep::CloseDeposits => 'c',
                            CapitalStep::OpenDeposits => 'o',
                            CapitalStep::ComputeEquity => 'e',
                            CapitalStep::ProcessWithdrawals => 'w',
                            CapitalStep::ProcessDeposits => 'd',
                            CapitalStep::FinalizeCycle => 'f',
                        },
                    });
                }
            }
        }
    }
    actions
}

/// One tracker over a vault whose deposits open and close: each window counts from the last flip.
#[cfg(feature = "vault")]
fn window_timeline() -> Value {
    use acta_maker_sdk::chain::vault::{
        CapitalAction, CapitalStep, VaultAccount, WindowPolicy, WindowTracker, next_action,
    };
    use std::time::{Duration, Instant};

    let (deposit_window, trading_window) = (3_600, 86_400);
    let policy = WindowPolicy {
        reopen: true,
        deposit_window: Duration::from_secs(deposit_window),
        trading_window: Duration::from_secs(trading_window),
    };
    let start = Instant::now();
    let mut tracker = WindowTracker::default();
    let passes: Value = [
        (0, false),
        (86_399, false),
        (86_400, false),
        (86_401, true),
        (90_000, true),
        (90_001, true),
        (90_002, false),
        (176_401, false),
        (176_402, false),
    ]
    .into_iter()
    .map(|(at, accepting)| {
        let mut data = vec![0; VaultAccount::LEN];
        data[..2].copy_from_slice(&[9, 1]);
        data[12] = u8::from(accepting) << 1;
        let clock = tracker.observe(accepting, start + Duration::from_secs(at));
        let action = next_action(&VaultAccount::parse(&data).unwrap(), clock, policy, at);
        json!({
            "at": at,
            "accepting_deposits": accepting,
            "action": match action {
                None => None,
                Some(CapitalAction::Step(CapitalStep::CloseDeposits)) => Some("close_deposits"),
                Some(CapitalAction::Step(CapitalStep::OpenDeposits)) => Some("open_deposits"),
                Some(other) => panic!("unexpected {other:?}"),
            },
        })
    })
    .collect();
    json!({
        "deposit_window_seconds": deposit_window,
        "trading_window_seconds": trading_window,
        "passes": passes,
    })
}

#[cfg(feature = "vault")]
#[test]
fn vault_funding_matches_the_shared_vectors() {
    use acta_maker_sdk::chain::vault::{VaultManager, VaultManagerArgs, VaultPositionRef};

    let key = |seed: u8| Pubkey::new_from_array([seed; 32]);
    let (main, second) = (key(3), key(4));
    let vault = VaultManager::new(VaultManagerArgs {
        program_id: Pubkey::new_from_array(ACTA_PROGRAM_ID),
        vault_id: [20; 32],
        actor: key(21),
        delegate_authority: key(23),
        main_mint: main,
        second_mint: second,
        share_mint: key(22),
        main_token_program: TOKEN_2022,
        second_token_program: TOKEN,
        second_leg_generation: 0,
    })
    .unwrap();
    let mut vectors = Vec::new();
    for (underlying, quote) in [(main, second), (second, main)] {
        for is_put in [false, true] {
            let position = VaultPositionRef {
                underlying_mint: underlying,
                quote_mint: quote,
                expiry_ts: 2_000_000_000,
                is_put,
                order_id: [40; 32],
            };
            vectors.push(json!({
                "underlying_mint": underlying.to_string(),
                "quote_mint": quote.to_string(),
                "expiry_ts": position.expiry_ts,
                "is_put": is_put,
                "order_id": hex::encode(position.order_id),
                "instruction": wire(&[vault.fund_holder_position(&position).unwrap()])[0],
            }));
        }
    }
    check("vault_fund_vectors.json", &json!(vectors));
}
