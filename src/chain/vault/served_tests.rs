use std::collections::BTreeSet;
use std::num::NonZeroU64;
use std::str::FromStr;
use std::sync::Mutex;

use base64::engine::general_purpose::STANDARD;
use serde_json::Value;
use solana_hash::Hash;
use solana_instruction::{AccountMeta, Instruction};
use solana_message::{AddressLookupTableAccount, Message, VersionedMessage, v0};
use solana_pubkey::Pubkey;
use uuid::Uuid;

use crate::terms::ChainTerms;
use crate::ws::types::SwapStaging;

use super::*;
use crate::chain::vault::structure_tests::{
    fixture_key as key, fixture_manager as manager, fixture_num as num, fixture_table as table,
};
use crate::chain::vault::{
    MAX_VAULT_SWAP_ROUTE_ACCOUNTS, PriceRoute, VaultManager, VaultStagedSlot, VaultStagingState,
    VaultTradeTerms,
};
use crate::types::OrderId;
use crate::ws::types::{SponsoredTxToSignData, SwapQuote, SwapQuoteData};

const FIXTURE: &str = include_str!("../../../tests/fixtures/vault_served_tx.json");
const BUY_FIXTURE: &str = include_str!("../../../tests/fixtures/vault_served_buy_tx.json");
const VAULT_BUY_FIXTURE: &str =
    include_str!("../../../tests/fixtures/vault_served_taker_buy_tx.json");
const BOUNDS: ComputeBudgetBounds = ComputeBudgetBounds {
    max_unit_limit: 400_000,
    max_unit_price_micro_lamports: 1_000,
};

fn cases() -> Vec<Value> {
    serde_json::from_str::<Vec<Value>>(FIXTURE).unwrap()
}

fn keeper(case: &Value) -> Pubkey {
    key(&case["keeper"])
}

fn terms(case: &Value) -> VaultTradeTerms {
    let p = &case["position"];
    VaultTradeTerms {
        underlying_mint: key(&p["underlying_mint"]),
        quote_mint: key(&p["quote_mint"]),
        expiry_ts: num(&p["expiry_ts"]),
        terms: ChainTerms::physical(p["is_put"].as_bool().unwrap(), num(&p["strike"])),
        taker_is_holder: false,
        quantity: num(&p["quantity"]),
        price: num(&p["price"]),
        valid_until: num(&p["valid_until"]),
        nonce: num(&p["nonce"]),
    }
}

fn served_tx(case: &Value) -> String {
    case["served"]["tx_base64"].as_str().unwrap().to_owned()
}

fn swap_request(case: &Value) -> SwapQuoteData {
    let swap = &case["swap"];
    SwapQuoteData {
        request_id: Uuid::from_str(swap["request_id"].as_str().unwrap()).unwrap(),
        vault_pda: manager(case, "swapper").addresses.vault.into(),
        mode: serde_json::from_value(swap["mode"].clone()).unwrap_or(VaultSwapMode::Rebalance),
        direction: serde_json::from_value(swap["direction"].clone()).unwrap(),
        amount: num(&swap["amount"]).to_string(),
        slippage_bps: u16::try_from(num(&swap["slippage_bps"])).unwrap(),
    }
}

fn swap_quote(case: &Value, tx_base64: String) -> SwapQuote {
    let swap = &case["swap"];
    SwapQuote {
        request_id: Uuid::from_str(swap["request_id"].as_str().unwrap()).unwrap(),
        execution_id: OrderId::new([4; 32]),
        mode: serde_json::from_value(swap["mode"].clone()).unwrap_or(VaultSwapMode::Rebalance),
        tx_base64,
        last_valid_block_height: 1,
        in_amount: match case["staging"]["amount_in"].as_u64() {
            Some(staged) => staged,
            None => num(&swap["amount"]),
        }
        .to_string(),
        quoted_out_amount: num(&swap["quoted_out_amount"]).to_string(),
        minimum_out_amount: num(&swap["minimum_out_amount"]).to_string(),
        valid_until: std::time::UNIX_EPOCH
            + std::time::Duration::from_secs(num(&swap["valid_until"])),
        staging: match serde_json::from_value::<String>(case["staging"]["mode"].clone()) {
            Ok(mode) if mode == "stage" => SwapStaging::Stage,
            Ok(_) => SwapStaging::Unstage,
            Err(_) => SwapStaging::None,
        },
    }
}

const SHARDS: [u16; 2] = [0, 1];

fn is_swap(case: &Value) -> bool {
    case["kind"] == "swap" || case["kind"] == "staging_swap"
}

fn header_len(case: &Value) -> usize {
    if case["staging"].is_object() { 36 } else { 27 }
}

/// The staging mint's route, if the case is a staging half.
fn staging_routes(case: &Value) -> Vec<PriceRoute> {
    case["staging"]["route"]
        .as_str()
        .map(|route| PriceRoute::parse(&hex::decode(route).unwrap()).unwrap())
        .into_iter()
        .collect()
}

fn price_routes(case: &Value) -> (PriceRoute, PriceRoute) {
    let route = |name: &str| {
        PriceRoute::parse(&hex::decode(case["swap"][name].as_str().unwrap()).unwrap()).unwrap()
    };
    assert_eq!(case["swap"]["shards"], serde_json::json!(SHARDS));
    (route("main_route"), route("second_route"))
}

/// Fixed accounts plus, for a recovery, the served price section.
fn swap_prefix(case: &Value) -> usize {
    if case["swap"]["mode"] != "recovery" {
        return 12;
    }
    let (main, second) = price_routes(case);
    let Some(staging) = staging_routes(case).pop() else {
        return 12
            + manager(case, "swapper")
                .price_section(&main, &second, 0)
                .unwrap()
                .len();
    };
    12 + second.accounts(Pubkey::default(), 0).len()
        + staging.accounts(Pubkey::default(), 1).len()
        + 2
        + main.accounts(Pubkey::default(), 1).len()
}

/// Slot before the request: empty at `generation - 1` to stage, holding the amount to unstage.
fn fixture_slot(case: &Value) -> VaultStagingState {
    let staging = &case["staging"];
    if !staging.is_object() {
        return VaultStagingState::default();
    }
    let generation = num(&staging["generation"]);
    if staging["mode"] == "stage" {
        return VaultStagingState {
            generation: generation - 1,
            open: None,
        };
    }
    VaultStagingState {
        generation,
        open: Some(VaultStagedSlot {
            mint: key(&staging["mint"]),
            from_leg: VaultLeg::Main,
            amount: num(&staging["amount_in"]),
            staged_at: 1,
        }),
    }
}

fn swap_intent<'a>(
    vault: &'a VaultManager,
    request: &'a SwapQuoteData,
    quote: &'a SwapQuote,
    routes: &'a (PriceRoute, PriceRoute),
    staging: &'a [PriceRoute],
    shards: &'a [u16],
    min_output_floor: u64,
) -> VaultSwapIntent<'a> {
    VaultSwapIntent {
        vault,
        request,
        quote,
        price_routes: PairPriceRoutes {
            main: &routes.0,
            second: &routes.1,
            staging,
            shards,
        },
        min_output_floor,
        min_staged_output: min_output_floor,
        account: vault.test_account(VaultStagingState::default()),
    }
}

fn verify_swap(
    case: &Value,
    request: &SwapQuoteData,
    quote: &SwapQuote,
    tables: &[AddressLookupTableAccount],
) -> Result<(), VaultIntentError> {
    let floor = num(&case["swap"]["minimum_out_amount"]);
    verify_swap_with_floor(case, request, quote, tables, floor)
}

fn verify_swap_with_floor(
    case: &Value,
    request: &SwapQuoteData,
    quote: &SwapQuote,
    tables: &[AddressLookupTableAccount],
    min_output_floor: u64,
) -> Result<(), VaultIntentError> {
    let vault = manager(case, "swapper");
    let routes = price_routes(case);
    let staging = staging_routes(case);
    let verdict = verify_vault_swap(
        &VaultSwapIntent {
            account: vault.test_account(fixture_slot(case)),
            ..swap_intent(
                &vault,
                request,
                quote,
                &routes,
                &staging,
                &SHARDS,
                min_output_floor,
            )
        },
        tables,
        BOUNDS,
    )
    .map(|_| ());
    if tables == [table(case)] {
        record_verdict(case, request, quote, min_output_floor, verdict.is_ok());
    }
    verdict
}

const VERDICTS: &str = concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/tests/fixtures/vault_swap_verdicts.json"
);

/// Shares every swap these tests judge with the Python and Go SDKs. `UPDATE_VECTORS=1` rewrites
/// the file.
fn record_verdict(
    case: &Value,
    request: &SwapQuoteData,
    quote: &SwapQuote,
    floor: u64,
    accepted: bool,
) {
    static SEEN: Mutex<BTreeSet<String>> = Mutex::new(BTreeSet::new());
    if std::env::var_os("UPDATE_VECTORS").is_none() {
        return;
    }
    let index = cases().iter().position(|other| other == case).unwrap();
    let valid_until = quote.valid_until.duration_since(std::time::UNIX_EPOCH);
    let entry = serde_json::json!({
        "case": index,
        "answers_request": quote.request_id == request.request_id,
        "mode": request.mode,
        "direction": request.direction,
        "amount": request.amount,
        "slippage_bps": request.slippage_bps,
        "floor": floor.to_string(),
        "quote": {
            "mode": quote.mode,
            "in_amount": quote.in_amount,
            "quoted_out_amount": quote.quoted_out_amount,
            "minimum_out_amount": quote.minimum_out_amount,
            "valid_until": valid_until.unwrap().as_secs(),
            "staging": quote.staging,
            "tx_base64": (quote.tx_base64 != served_tx(case)).then_some(&quote.tx_base64),
        },
        "accepted": accepted,
    });
    let mut seen = SEEN.lock().unwrap();
    let _ = seen.insert(entry.to_string());
    let entries: Vec<&str> = seen.iter().map(String::as_str).collect();
    std::fs::write(VERDICTS, format!("[\n{}\n]\n", entries.join(",\n"))).unwrap();
}

#[test]
fn stored_swap_verdicts_hold() {
    if std::env::var_os("UPDATE_VECTORS").is_some() {
        return;
    }
    let cases = cases();
    let text = |value: &Value| value.as_str().unwrap().to_owned();
    let stored = std::fs::read_to_string(VERDICTS).unwrap();
    for (row, entry) in serde_json::from_str::<Vec<Value>>(&stored)
        .unwrap()
        .iter()
        .enumerate()
    {
        let case = &cases[usize::try_from(num(&entry["case"])).unwrap()];
        let served = &entry["quote"];
        let request = SwapQuoteData {
            mode: serde_json::from_value(entry["mode"].clone()).unwrap(),
            direction: serde_json::from_value(entry["direction"].clone()).unwrap(),
            amount: text(&entry["amount"]),
            slippage_bps: u16::try_from(num(&entry["slippage_bps"])).unwrap(),
            ..swap_request(case)
        };
        let mut quote = SwapQuote {
            mode: serde_json::from_value(served["mode"].clone()).unwrap(),
            in_amount: text(&served["in_amount"]),
            quoted_out_amount: text(&served["quoted_out_amount"]),
            minimum_out_amount: text(&served["minimum_out_amount"]),
            valid_until: std::time::UNIX_EPOCH
                + std::time::Duration::from_secs(num(&served["valid_until"])),
            staging: serde_json::from_value(served["staging"].clone()).unwrap(),
            ..swap_quote(
                case,
                served["tx_base64"]
                    .as_str()
                    .map_or_else(|| served_tx(case), str::to_owned),
            )
        };
        if entry["answers_request"] == false {
            quote.request_id = Uuid::nil();
        }
        let floor = text(&entry["floor"]).parse().unwrap();
        assert_eq!(
            verify_swap_with_floor(case, &request, &quote, &[table(case)], floor).is_ok(),
            entry["accepted"].as_bool().unwrap(),
            "row {row}"
        );
    }
}

fn verify(
    case: &Value,
    tx_base64: &str,
    tables: &[AddressLookupTableAccount],
) -> Result<(), VaultIntentError> {
    let terms = terms_or_default(case);
    let order_id = match case["position"]["order_id"].as_str() {
        Some(hex) => OrderId::from_hex(hex).unwrap(),
        None => OrderId::new([0; 32]),
    };
    let to_sign = &SponsoredTxToSignData {
        order_id,
        tx_base64: tx_base64.to_owned(),
        last_valid_block_height: 1,
        signature_deadline_at: std::time::UNIX_EPOCH,
    };
    match case["kind"].as_str().unwrap() {
        "vault_taker" => {
            let writer = manager(case, "writer");
            verify_vault_open(
                to_sign,
                &VaultOpenIntent::Sale {
                    keeper: keeper(case),
                    writer: &writer,
                    maker_owner: key(&case["maker_owner"]),
                    maker_quote_signer: key(&case["position"]["quote_signer"]),
                    terms,
                },
                tables,
                BOUNDS,
            )
            .map(|_| ())
        }
        "vault_to_vault" => {
            let (writer, holder) = (manager(case, "writer"), manager(case, "holder"));
            verify_vault_open(
                to_sign,
                &VaultOpenIntent::BetweenVaults {
                    keeper: keeper(case),
                    writer: &writer,
                    holder: &holder,
                    terms,
                },
                tables,
                BOUNDS,
            )
            .map(|_| ())
        }
        "vault_maker" => {
            let holder = manager(case, "maker");
            verify_vault_open(
                to_sign,
                &VaultOpenIntent::Fill {
                    keeper: keeper(case),
                    holder: &holder,
                    taker: key(&case["taker"]),
                    terms,
                },
                tables,
                BOUNDS,
            )
            .map(|_| ())
        }
        "swap" | "staging_swap" => verify_swap(
            case,
            &swap_request(case),
            &swap_quote(case, tx_base64.to_owned()),
            tables,
        ),
        other => panic!("unknown case {other}"),
    }
}

fn terms_or_default(case: &Value) -> VaultTradeTerms {
    if case["position"].is_object() {
        terms(case)
    } else {
        VaultTradeTerms {
            underlying_mint: Pubkey::default(),
            quote_mint: Pubkey::default(),
            expiry_ts: 0,
            terms: ChainTerms::physical(false, 0),
            taker_is_holder: false,
            quantity: 0,
            price: 0,
            valid_until: 0,
            nonce: 0,
        }
    }
}

fn decoded(case: &Value) -> (Pubkey, Vec<Instruction>) {
    let served = ServedMessage::decode(&served_tx(case), &[table(case)]).unwrap();
    (served.keys[0].0, served.instructions)
}

fn encode(message: VersionedMessage) -> String {
    let signers = usize::from(message.header().num_required_signatures);
    let mut bytes = vec![u8::try_from(signers).unwrap()];
    bytes.extend(std::iter::repeat_n(0u8, signers * 64));
    bytes.extend(message.serialize());
    STANDARD.encode(bytes)
}

fn compile(payer: Pubkey, ixs: &[Instruction], tables: &[AddressLookupTableAccount]) -> String {
    encode(VersionedMessage::V0(
        v0::Message::try_compile(&payer, ixs, tables, Hash::new_from_array([9; 32])).unwrap(),
    ))
}

/// The swap follows the compute budget and any setup.
fn swap_index(case: &Value) -> usize {
    2 + usize::try_from(num(&case["swap"]["setup"])).unwrap()
}

/// Bytes whose change must be rejected; stake-pool accounts are the stake-pool program's to check.
fn route_start(case: &Value, index: usize, ix: &Instruction) -> (usize, usize) {
    if is_swap(case) && index == swap_index(case) {
        (swap_prefix(case), header_len(case))
    } else if STAKE_POOL_PROGRAM_IDS.contains(&ix.program_id) {
        (2, ix.data.len())
    } else {
        (ix.accounts.len(), ix.data.len())
    }
}

#[test]
fn every_served_fixture_verifies() {
    let cases = cases();
    assert_eq!(cases.len(), 21);
    for case in &cases {
        verify(case, &served_tx(case), &[table(case)])
            .unwrap_or_else(|error| panic!("{} rejected: {error}", case["kind"]));
    }
}

#[test]
fn vault_open_fixtures_record_bounded_v0_alt_wire_sizes() {
    for case in cases().iter().filter(|case| case["position"].is_object()) {
        let bytes = STANDARD.decode(served_tx(case)).unwrap();
        let recorded = usize::try_from(num(&case["wire_bytes"])).unwrap();
        assert_eq!(
            bytes.len(),
            recorded,
            "{} fixture size drifted",
            case["kind"]
        );
        assert!(
            recorded <= MAX_TRANSACTION_WIRE_BYTES,
            "{} is {recorded} bytes",
            case["kind"]
        );
        let served = ServedMessage::decode(&served_tx(case), &[table(case)]).unwrap();
        assert!(served.is_version_zero, "{} is not v0", case["kind"]);
        assert!(
            served.has_lookup_table,
            "{} has no address lookup table",
            case["kind"]
        );
    }
}

#[test]
fn recompiled_v0_messages_verify_and_legacy_opens_are_rejected() {
    for case in &cases() {
        let (payer, ixs) = decoded(case);
        let table = table(case);
        assert_eq!(
            compile(payer, &ixs, std::slice::from_ref(&table)),
            served_tx(case)
        );
        let legacy = encode(VersionedMessage::Legacy(Message::new_with_blockhash(
            &ixs,
            Some(&payer),
            &Hash::new_from_array([3; 32]),
        )));
        if is_swap(case) {
            verify(case, &legacy, &[]).unwrap();
        } else {
            assert_eq!(
                verify(case, &legacy, &[]),
                Err(VaultIntentError::OpenRequiresVersionZero)
            );
        }
    }
}

#[test]
fn any_account_flag_or_data_change_is_rejected() {
    for case in &cases() {
        let (payer, ixs) = decoded(case);
        let tables = [table(case)];
        let baseline = compile(payer, &ixs, &tables);
        let rejects = |mutated: &[Instruction], what: String| {
            let tx = compile(payer, mutated, &tables);
            if tx != baseline {
                assert!(
                    verify(case, &tx, &tables).is_err(),
                    "{} accepted {what}",
                    case["kind"]
                );
            }
        };
        for (index, ix) in ixs.iter().enumerate() {
            let (route_accounts, route_data) = route_start(case, index, ix);
            for position in 0..route_accounts {
                let mut replaced = ixs.clone();
                replaced[index].accounts[position].pubkey = Pubkey::new_unique();
                rejects(&replaced, format!("ix {index} account {position} replaced"));
                // A hop may write a price-section account it carries (prices are read first).
                let hop_writable = is_swap(case)
                    && index == swap_index(case)
                    && position >= 14
                    && ix.accounts[route_accounts..]
                        .iter()
                        .any(|meta| meta.pubkey == ix.accounts[position].pubkey);
                if replaced[index].accounts[position].pubkey != payer && !hop_writable {
                    let mut writable = ixs.clone();
                    let meta = &mut writable[index].accounts[position];
                    meta.is_writable = !meta.is_writable;
                    rejects(&writable, format!("ix {index} account {position} writable"));
                    let mut signer = ixs.clone();
                    signer[index].accounts[position].is_signer = true;
                    rejects(&signer, format!("ix {index} account {position} signer"));
                }
            }
            let mut program = ixs.clone();
            program[index].program_id = Pubkey::new_unique();
            rejects(&program, format!("ix {index} program"));
            if index < 2 {
                continue;
            }
            for byte in 0..route_data {
                let mut data = ixs.clone();
                data[index].data[byte] ^= 1;
                rejects(&data, format!("ix {index} data byte {byte}"));
            }
            let mut longer = ixs.clone();
            longer[index].data.push(0);
            rejects(&longer, format!("ix {index} trailing data"));
        }
    }
}

#[test]
fn extra_missing_or_reordered_instructions_are_rejected() {
    for case in &cases() {
        let (payer, ixs) = decoded(case);
        let tables = [table(case)];
        let transfer = Instruction {
            program_id: SYSTEM_PROGRAM_ID,
            accounts: vec![
                AccountMeta::new(payer, true),
                AccountMeta::new(Pubkey::new_unique(), false),
            ],
            data: [2, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0].to_vec(),
        };
        for index in 0..=ixs.len() {
            let mut extra = ixs.clone();
            extra.insert(index, transfer.clone());
            assert!(verify(case, &compile(payer, &extra, &tables), &tables).is_err());
        }
        for index in 0..ixs.len() {
            let mut missing = ixs.clone();
            missing.remove(index);
            let optional_setup = is_swap(case) && (2..swap_index(case)).contains(&index);
            assert_eq!(
                verify(case, &compile(payer, &missing, &tables), &tables).is_ok(),
                optional_setup
            );
        }
        let mut swapped = ixs.clone();
        swapped.swap(0, 1);
        assert!(verify(case, &compile(payer, &swapped, &tables), &tables).is_err());
        if let Some(position) = ixs
            .iter()
            .position(|ix| ix.program_id == ASSOCIATED_TOKEN_PROGRAM_ID)
        {
            let mut rent = ixs.clone();
            rent[position].accounts.push(AccountMeta::new_readonly(
                solana_pubkey::pubkey!("SysvarRent111111111111111111111111111111111"),
                false,
            ));
            assert!(matches!(
                verify(case, &compile(payer, &rent, &tables), &tables),
                Err(VaultIntentError::AccountCount { .. })
            ));
        }
    }
}

#[test]
fn wrong_payer_budget_or_table_is_rejected() {
    for case in &cases() {
        let (payer, ixs) = decoded(case);
        let tables = [table(case)];
        assert!(matches!(
            verify(case, &compile(Pubkey::new_unique(), &ixs, &tables), &tables),
            Err(VaultIntentError::FeePayer { .. })
        ));
        assert!(matches!(
            verify(case, &served_tx(case), &[]),
            Err(VaultIntentError::MissingLookupTable(_))
        ));
        let mut limit = ixs.clone();
        limit[0].data[1..].copy_from_slice(&400_001u32.to_le_bytes());
        assert!(matches!(
            verify(case, &compile(payer, &limit, &tables), &tables),
            Err(VaultIntentError::ComputeUnitLimit { limit: 400_001, .. })
        ));
        let mut price = ixs.clone();
        price[1].data[1..].copy_from_slice(&1_001u64.to_le_bytes());
        assert!(matches!(
            verify(case, &compile(payer, &price, &tables), &tables),
            Err(VaultIntentError::ComputeUnitPrice { price: 1_001, .. })
        ));
        let mut lower = ixs.clone();
        lower[0].data[1..].copy_from_slice(&200_000u32.to_le_bytes());
        verify(case, &compile(payer, &lower, &tables), &tables).unwrap();
    }
}

#[test]
fn open_terms_and_counterparties_are_bound() {
    for case in cases().iter().filter(|case| case["position"].is_object()) {
        let tx = served_tx(case);
        let tables = [table(case)];
        for field in [
            "strike",
            "quantity",
            "price",
            "valid_until",
            "nonce",
            "expiry_ts",
            "is_put",
        ] {
            let mut changed = case.clone();
            let p = &mut changed["position"];
            p[field] = match field {
                "is_put" => (!p[field].as_bool().unwrap()).into(),
                "valid_until" => (num(&p[field]) - 1).into(),
                _ => (num(&p[field]) + 1).into(),
            };
            assert!(verify(&changed, &tx, &tables).is_err());
        }
        let mut stranger = case.clone();
        match case["kind"].as_str().unwrap() {
            "vault_taker" => stranger["maker_owner"] = Pubkey::new_unique().to_string().into(),
            "vault_maker" => stranger["taker"] = Pubkey::new_unique().to_string().into(),
            _ => stranger["holder"]["vault_id"] = hex::encode([0x77; 32]).into(),
        }
        assert!(verify(&stranger, &tx, &tables).is_err());
        let mut signer = case.clone();
        signer["position"]["quote_signer"] = Pubkey::new_unique().to_string().into();
        signer["holder"]["delegate_authority"] = signer["position"]["quote_signer"].clone();
        signer["maker"]["delegate_authority"] = signer["position"]["quote_signer"].clone();
        assert!(verify(&signer, &tx, &tables).is_err());
    }
}

#[test]
fn vault_writer_builder_refuses_a_buy_before_constructing_instructions() {
    let case = cases()
        .into_iter()
        .find(|case| case["kind"] == "vault_taker")
        .expect("vault taker fixture");
    let mut trade_terms = terms(&case);
    trade_terms.taker_is_holder = true;

    assert!(matches!(
        manager(&case, "writer").open_position_as_writer(
            Pubkey::new_unique(),
            Pubkey::new_unique(),
            &trade_terms,
        ),
        Err(VaultChainError::InvalidInput(
            "vault_buys_through_open_from"
        ))
    ));
}

#[test]
fn quote_signature_must_verify() {
    for case in cases().iter().filter(|case| case["position"].is_object()) {
        let (payer, mut ixs) = decoded(case);
        let tables = [table(case)];
        let ed = ixs.len() - 2;
        ixs[ed].data[60] ^= 1;
        assert_eq!(
            verify(case, &compile(payer, &ixs, &tables), &tables),
            Err(VaultIntentError::QuoteSignature(
                "signature does not verify"
            ))
        );
    }
}

#[test]
fn swap_refuses_a_manager_from_before_a_second_leg_roll() {
    let case = cases()
        .into_iter()
        .find(|case| case["kind"] == "swap")
        .unwrap();
    let tables = [table(&case)];
    let request = swap_request(&case);
    let quote = swap_quote(&case, served_tx(&case));
    let vault = manager(&case, "swapper");
    let routes = price_routes(&case);
    let mut rolled = vault.test_account(VaultStagingState::default());
    rolled.second_leg_generation = 1;
    assert!(matches!(
        verify_vault_swap(
            &VaultSwapIntent {
                account: rolled,
                ..swap_intent(&vault, &request, &quote, &routes, &[], &SHARDS, 1)
            },
            &tables,
            BOUNDS,
        ),
        Err(VaultIntentError::Intent(VaultChainError::SecondLegRolled))
    ));
}

#[test]
fn swap_terms_follow_the_request() {
    let tables_of = |case: &Value| [table(case)];
    for case in cases().iter().filter(|case| case["kind"] == "swap") {
        let tables = tables_of(case);
        let request = swap_request(case);
        let quote = swap_quote(case, served_tx(case));
        verify_swap(case, &request, &quote, &tables).unwrap();
        let mut loose = quote.clone();
        loose.minimum_out_amount = "1".into();
        assert!(matches!(
            verify_swap(case, &request, &loose, &tables),
            Err(VaultIntentError::Terms(_))
        ));
        let mut bigger = request.clone();
        bigger.amount = "1000001".into();
        assert!(matches!(
            verify_swap(case, &bigger, &quote, &tables),
            Err(VaultIntentError::Terms(_))
        ));
        let mut other = request.clone();
        other.request_id = Uuid::new_v4();
        assert!(verify_swap(case, &other, &quote, &tables).is_err());
        let mut recovery = request.clone();
        recovery.mode = VaultSwapMode::Recovery;
        recovery.direction = VaultSwapDirection::MainToSecond;
        let mut recovery_quote = quote.clone();
        recovery_quote.mode = VaultSwapMode::Recovery;
        assert!(matches!(
            verify_swap(case, &recovery, &recovery_quote, &tables),
            Err(VaultIntentError::Terms(_))
        ));
        let mut reversed = request.clone();
        reversed.direction = match request.direction {
            VaultSwapDirection::MainToSecond => VaultSwapDirection::SecondToMain,
            _ => VaultSwapDirection::MainToSecond,
        };
        assert!(matches!(
            verify_swap(case, &reversed, &quote, &tables),
            Err(VaultIntentError::Route(_))
        ));
        for (field, value) in [("min", "1991"), ("valid", "1000101")] {
            let mut changed = quote.clone();
            match field {
                "min" => changed.minimum_out_amount = value.into(),
                _ => {
                    changed.valid_until = std::time::UNIX_EPOCH
                        + std::time::Duration::from_secs(value.parse().expect("seconds"));
                }
            }
            assert!(matches!(
                verify_swap(case, &request, &changed, &tables),
                Err(VaultIntentError::Data { .. })
            ));
        }
        let vault = manager(case, "swapper");
        let routes = price_routes(case);
        let with = |routes: &(PriceRoute, PriceRoute), shards: &[u16], quote: &SwapQuote| {
            verify_vault_swap(
                &swap_intent(&vault, &request, quote, routes, &[], shards, 1),
                &tables,
                BOUNDS,
            )
            .map(|_| ())
        };
        // A rebalance reads no prices: any shard set verifies.
        with(&routes, &[2], &quote).unwrap();
        let crossed = (routes.1.clone(), routes.0.clone());
        assert!(matches!(
            with(&crossed, &SHARDS, &quote),
            Err(VaultIntentError::Intent(VaultChainError::InvalidInput(_)))
        ));
    }
}

#[test]
fn staging_swaps_bind_step_leg_and_staging_route() {
    let staged: Vec<Value> = cases()
        .into_iter()
        .filter(|case| case["kind"] == "staging_swap")
        .collect();
    assert_eq!(staged.len(), 3);
    for case in &staged {
        let tables = [table(case)];
        let request = swap_request(case);
        let quote = swap_quote(case, served_tx(case));
        let step = quote.staging.step().unwrap();
        verify_swap(case, &request, &quote, &tables).unwrap();

        let mut unstaged = quote.clone();
        unstaged.staging = SwapStaging::None;
        assert!(verify_swap(case, &request, &unstaged, &tables).is_err());
        let mut flipped = quote.clone();
        flipped.staging = match step {
            VaultStagingStep::Stage => SwapStaging::Unstage,
            VaultStagingStep::Unstage => SwapStaging::Stage,
        };
        assert!(verify_swap(case, &request, &flipped, &tables).is_err());
        let mut reversed = request.clone();
        reversed.direction = match request.direction {
            VaultSwapDirection::MainToSecond => VaultSwapDirection::SecondToMain,
            _ => VaultSwapDirection::MainToSecond,
        };
        assert!(verify_swap(case, &reversed, &quote, &tables).is_err());

        let vault = manager(case, "swapper");
        let routes = price_routes(case);
        assert_eq!(
            verify_vault_swap(
                &VaultSwapIntent {
                    account: vault.test_account(fixture_slot(case)),
                    ..swap_intent(&vault, &request, &quote, &routes, &[], &SHARDS, 1)
                },
                &tables,
                BOUNDS,
            )
            .map(|_| ()),
            Err(VaultIntentError::PriceSection("staging"))
        );

        // A stage is floored by the staging-mint floor; zero refuses stages.
        let mut other_amount = request.clone();
        other_amount.amount = "1".into();
        let floored = verify_swap_with_floor(case, &request, &quote, &tables, u64::MAX);
        assert_eq!(
            floored,
            Err(VaultIntentError::Terms(
                "minimum output is below the operator's floor"
            ))
        );
        let unfloored = verify_swap_with_floor(case, &request, &quote, &tables, 0);
        match step {
            VaultStagingStep::Stage => {
                assert_eq!(
                    verify_swap(case, &other_amount, &quote, &tables),
                    Err(VaultIntentError::Terms("quoted input differs from request"))
                );
                assert_eq!(
                    unfloored,
                    Err(VaultIntentError::Terms("the operator refuses staged swaps"))
                );
            }
            _ => {
                assert_ne!(quote.in_amount, request.amount);
                verify_swap(case, &other_amount, &quote, &tables).unwrap();
                unfloored.unwrap();
            }
        }
    }
}

#[test]
fn staging_halves_name_the_vaults_slot() {
    for case in cases().iter().filter(|case| case["kind"] == "staging_swap") {
        let tables = [table(case)];
        let request = swap_request(case);
        let quote = swap_quote(case, served_tx(case));
        let vault = manager(case, "swapper");
        let routes = price_routes(case);
        let staging = staging_routes(case);
        let slot = fixture_slot(case);
        let with = |slot: VaultStagingState| {
            verify_vault_swap(
                &VaultSwapIntent {
                    account: vault.test_account(slot),
                    ..swap_intent(&vault, &request, &quote, &routes, &staging, &SHARDS, 1)
                },
                &tables,
                BOUNDS,
            )
            .map(|_| ())
        };
        with(slot).unwrap();
        let stale = Err(VaultIntentError::Terms(
            "staging generation does not name the vault's slot",
        ));
        for generation in [slot.generation - 1, slot.generation + 1] {
            assert_eq!(with(VaultStagingState { generation, ..slot }), stale);
        }
        let open = VaultStagedSlot {
            mint: key(&case["staging"]["mint"]),
            from_leg: VaultLeg::Second,
            amount: num(&case["staging"]["amount_in"]),
            staged_at: 1,
        };
        if quote.staging == SwapStaging::Stage {
            assert_eq!(
                with(VaultStagingState {
                    open: Some(open),
                    ..slot
                }),
                Err(VaultIntentError::Terms(
                    "a stage needs an empty staging slot"
                ))
            );
            assert_eq!(
                with(VaultStagingState {
                    generation: u64::MAX,
                    open: None
                }),
                stale
            );
            continue;
        }
        assert_eq!(
            with(VaultStagingState { open: None, ..slot }),
            Err(VaultIntentError::Terms("nothing is staged to unstage"))
        );
        for amount in [open.amount - 1, open.amount + 1] {
            assert_eq!(
                with(VaultStagingState {
                    open: Some(VaultStagedSlot { amount, ..open }),
                    ..slot
                }),
                Err(VaultIntentError::Terms(
                    "an unstage must spend the whole staged amount"
                ))
            );
        }
        assert_eq!(
            with(VaultStagingState {
                open: Some(VaultStagedSlot {
                    mint: Pubkey::new_unique(),
                    ..open
                }),
                ..slot
            }),
            Err(VaultIntentError::Terms(
                "unstage names another staging mint"
            ))
        );
    }
}

#[test]
fn slippage_minimum_is_floored_like_the_router() {
    for case in cases().iter().filter(|case| case["kind"] == "swap") {
        let tables = [table(case)];
        let request = swap_request(case);
        let mut quote = swap_quote(case, served_tx(case));
        quote.quoted_out_amount = "2001".into();
        verify_swap(case, &request, &quote, &tables).unwrap();

        let mut below = quote.clone();
        below.minimum_out_amount = "1989".into();
        assert_eq!(
            verify_swap(case, &request, &below, &tables),
            Err(VaultIntentError::Terms(
                "minimum output exceeds the requested slippage"
            ))
        );
        assert_eq!(
            verify_swap_with_floor(case, &request, &quote, &tables, 1991),
            Err(VaultIntentError::Terms(
                "minimum output is below the operator's floor"
            ))
        );
    }
}

#[test]
fn served_minimum_below_the_operator_floor_is_rejected() {
    for case in cases().iter().filter(|case| case["kind"] == "swap") {
        let (payer, mut ixs) = decoded(case);
        let tables = [table(case)];
        let request = swap_request(case);
        let kind = VaultSwapKind::Rebalance {
            second_to_main: request.direction == VaultSwapDirection::SecondToMain,
        };
        let (prefix, s) = (swap_prefix(case), swap_index(case));
        ixs[s] = manager(case, "swapper")
            .swap(
                kind,
                &VaultSwapPlan {
                    amount_in: num(&case["swap"]["amount"]),
                    minimum_out: NonZeroU64::new(1),
                    valid_until: num(&case["swap"]["valid_until"]),
                    hops: served_hops(
                        ixs[s].data[header_len(case) - 1],
                        &ixs[s].data[header_len(case)..],
                        &ixs[s].accounts[prefix..],
                    )
                    .unwrap(),
                },
            )
            .unwrap();
        let mut quote = swap_quote(case, compile(payer, &ixs, &tables));
        quote.quoted_out_amount = "1".into();
        quote.minimum_out_amount = "1".into();
        verify_swap_with_floor(case, &request, &quote, &tables, 0).unwrap();
        assert_eq!(
            verify_swap(case, &request, &quote, &tables),
            Err(VaultIntentError::Terms(
                "minimum output is below the operator's floor"
            ))
        );
        quote.quoted_out_amount = "2000".into();
        assert_eq!(
            verify_swap_with_floor(case, &request, &quote, &tables, 0),
            Err(VaultIntentError::Terms(
                "minimum output exceeds the requested slippage"
            ))
        );
    }
}

/// Re-encodes the served swap with `hops`, skipping the builder's own checks.
fn with_hops(case: &Value, swap: &Instruction, hops: &[VaultSwapHop]) -> Instruction {
    let prefix = swap_prefix(case);
    let mut ix = swap.clone();
    ix.accounts.truncate(prefix);
    let header = header_len(case);
    ix.data.truncate(header);
    ix.data[header - 1] = u8::try_from(hops.len()).unwrap();
    for hop in hops {
        ix.data.push(u8::try_from(hop.accounts.len()).unwrap());
        ix.data
            .extend_from_slice(&u16::try_from(hop.data.len()).unwrap().to_le_bytes());
        match hop.amount_offset {
            Some(amount) => {
                ix.data.extend_from_slice(&amount.offset.to_le_bytes());
                ix.data.extend_from_slice(&amount.num.to_le_bytes());
                ix.data.extend_from_slice(&amount.den.to_le_bytes());
            }
            None => ix.data.extend_from_slice(&u16::MAX.to_le_bytes()),
        }
        ix.data.extend_from_slice(&hop.data);
        ix.accounts.extend([
            AccountMeta::new_readonly(hop.program, false),
            AccountMeta::new(hop.source, false),
            AccountMeta::new(hop.destination, false),
        ]);
        ix.accounts.extend(hop.accounts.iter().cloned());
    }
    ix
}

#[test]
fn swap_hops_are_confined_and_bounded() {
    for case in cases().iter().filter(|case| is_swap(case)) {
        let (payer, ixs) = decoded(case);
        let tables = [table(case)];
        let vault = manager(case, "swapper");
        let (prefix, s) = (swap_prefix(case), swap_index(case));
        let hops = served_hops(
            ixs[s].data[header_len(case) - 1],
            &ixs[s].data[header_len(case)..],
            &ixs[s].accounts[prefix..],
        )
        .unwrap();
        assert_eq!(hops.len() as u64, num(&case["swap"]["hops"]));
        assert_eq!(with_hops(case, &ixs[s], &hops), ixs[s]);
        let check = |hops: &[VaultSwapHop]| {
            let mut mutated = ixs.clone();
            mutated[s] = with_hops(case, &ixs[s], hops);
            let quote = swap_quote(case, compile(payer, &mutated, &tables));
            verify_swap(case, &swap_request(case), &quote, &tables)
        };
        let raw = |mutate: &dyn Fn(&mut Instruction)| {
            let mut mutated = ixs.clone();
            mutate(&mut mutated[s]);
            let quote = swap_quote(case, compile(payer, &mutated, &tables));
            verify_swap(case, &swap_request(case), &quote, &tables)
        };
        let last = hops.len() - 1;
        let edit = |index: usize, change: &dyn Fn(&mut VaultSwapHop)| {
            let mut hops = hops.clone();
            change(&mut hops[index]);
            hops
        };

        check(&edit(last, &|hop| {
            hop.accounts
                .push(AccountMeta::new(Pubkey::new_unique(), false));
            hop.data.push(7);
        }))
        .unwrap();
        assert!(matches!(
            raw(&|ix| ix
                .accounts
                .push(AccountMeta::new(Pubkey::new_unique(), false))),
            Err(VaultIntentError::AccountCount { .. })
        ));
        assert!(matches!(
            raw(&|ix| ix.data.push(0)),
            Err(VaultIntentError::Data { .. })
        ));
        assert_eq!(
            raw(&|ix| ix.data[header_len(case) - 1] += 1),
            Err(VaultIntentError::Route("swap hops are truncated"))
        );
        assert_eq!(
            raw(&|ix| ix.accounts[prefix].is_writable = true),
            Err(VaultIntentError::Route(
                "route makes a read-only account writable"
            ))
        );
        assert!(matches!(
            raw(&|ix| ix.data[header_len(case) - 1] = 0),
            Err(VaultIntentError::Route(_))
        ));
        assert!(matches!(
            raw(&|ix| ix.accounts[11].pubkey = Pubkey::new_unique()),
            Err(VaultIntentError::Account { index, position: 11, .. }) if index == s
        ));
        assert!(matches!(
            check(&edit(0, &|hop| {
                while hop.accounts.len() <= MAX_VAULT_SWAP_ROUTE_ACCOUNTS {
                    hop.accounts
                        .push(AccountMeta::new_readonly(Pubkey::new_unique(), false));
                }
            })),
            Err(VaultIntentError::Route(_))
        ));
        let with_offset = |index: usize, offset: u16, num: u64, den: u64| {
            check(&edit(index, &|hop| {
                hop.data.resize(9, 0);
                hop.amount_offset = Some(VaultSwapAmountOffset { offset, num, den });
            }))
        };
        assert!(matches!(
            with_offset(0, 0, 1, 1),
            Err(VaultIntentError::Route(_))
        ));
        if hops.len() > 1 {
            with_offset(1, 1, 1_081_430_937_307, 1_000_000_000_000).unwrap();
            for (offset, num, den) in [(2, 1, 1), (1, 0, 1), (1, 1, 0)] {
                assert!(matches!(
                    with_offset(1, offset, num, den),
                    Err(VaultIntentError::Route(_))
                ));
            }
        }
        // Exponent `merge` burns the input leg's PT mint; a Generic SY redeem the staging mint.
        let burned = if case["staging"].is_object() {
            ixs[s].accounts[7].pubkey
        } else if swap_request(case).direction == VaultSwapDirection::MainToSecond {
            ixs[s].accounts[5].pubkey
        } else {
            ixs[s].accounts[6].pubkey
        };
        // Setup instructions may share the served hop's accounts, so the shape goes in front.
        let shaped = edit(0, &|hop| {
            let shape = [
                AccountMeta::new(vault.addresses.vault, false),
                AccountMeta::new(hop.destination, false),
                AccountMeta::new(Pubkey::new_unique(), false),
                AccountMeta::new(Pubkey::new_unique(), false),
                AccountMeta::new(hop.source, false),
                AccountMeta::new(Pubkey::new_unique(), false),
                AccountMeta::new(burned, false),
                AccountMeta::new_readonly(TOKEN_PROGRAM_ID, false),
            ];
            hop.accounts.splice(0..0, shape);
        });
        check(&shaped).unwrap();
        let mut global_config = shaped.clone();
        global_config[0]
            .accounts
            .push(AccountMeta::new(vault.addresses.global_config, false));
        assert_eq!(
            check(&global_config),
            Err(VaultIntentError::Route(
                "route makes a read-only account writable"
            ))
        );
        for pinned in [
            vault.addresses.global_config,
            vault.addresses.swap_venues,
            vault.addresses.manager_stake_ata,
            hops[0].program,
        ] {
            assert_eq!(
                check(&edit(last, &|hop| hop
                    .accounts
                    .push(AccountMeta::new(pinned, false)))),
                Err(VaultIntentError::Route(
                    "route makes a read-only account writable"
                ))
            );
        }
        // A recovery reads its prices before hops; its MAIN tail stays pinned.
        let recovery = case["swap"]["mode"] == "recovery";
        if recovery {
            let price_end = prefix - 2 - price_routes(case).0.accounts(Pubkey::default(), 1).len();
            for priced in [
                ixs[s].accounts[12].pubkey,
                ixs[s].accounts[price_end - 1].pubkey,
            ] {
                check(&edit(last, &|hop| {
                    hop.accounts.push(AccountMeta::new(priced, false))
                }))
                .unwrap();
            }
        }
        assert_eq!(
            check(&edit(0, &|hop| hop
                .accounts
                .push(AccountMeta::new_readonly(payer, false)))),
            Err(VaultIntentError::Route("route uses the fee payer"))
        );
        assert!(
            check(&edit(0, &|hop| hop
                .accounts
                .push(AccountMeta::new_readonly(Pubkey::new_unique(), true))))
            .is_err()
        );
        assert!(matches!(
            check(&edit(last, &|hop| hop
                .accounts
                .retain(|meta| meta.pubkey != hop.destination))),
            Err(VaultIntentError::Route(_))
        ));
        assert!(matches!(
            check(&edit(last, &|hop| hop.destination = hop.source)),
            Err(VaultIntentError::Route(_))
        ));
        assert!(matches!(
            check(&edit(0, &|hop| hop.data.clear())),
            Err(VaultIntentError::Route(_))
        ));
        let mut five = hops.clone();
        while five.len() < 5 {
            five.insert(0, hops[0].clone());
        }
        assert!(matches!(check(&five), Err(VaultIntentError::Route(_))));

        let vault_key = vault.addresses.vault;
        let scratch = ata(&vault_key, &Pubkey::new_unique(), &TOKEN_PROGRAM_ID);
        check(&edit(0, &|hop| {
            hop.accounts.push(AccountMeta::new(scratch, false))
        }))
        .unwrap();
        if last > 0 {
            assert_eq!(
                check(&edit(last, &|hop| hop
                    .accounts
                    .push(AccountMeta::new(hops[0].source, false)))),
                Err(VaultIntentError::Route(
                    "a leg ATA may appear only as its hop's source or destination"
                ))
            );
        }
        let share_mint = vault.args.share_mint;
        for share in [share_mint, ata(&vault_key, &share_mint, &TOKEN_PROGRAM_ID)] {
            assert_eq!(
                check(&edit(0, &|hop| hop
                    .accounts
                    .push(AccountMeta::new_readonly(share, false)))),
                Err(VaultIntentError::Route(
                    "route touches the vault share mint or its share account"
                ))
            );
        }

        if recovery {
            assert_eq!(
                raw(&|ix| ix.accounts[12].pubkey = Pubkey::new_unique()),
                Err(VaultIntentError::PriceSection("second"))
            );
        }
    }
}

#[test]
fn swap_setup_is_vault_scratch_or_a_pinned_pool_update() {
    let case = cases()
        .into_iter()
        .find(|case| {
            case["swap"]["setup"]
                .as_u64()
                .is_some_and(|setup| setup > 0)
        })
        .unwrap();
    let (payer, ixs) = decoded(&case);
    let tables = [table(&case)];
    let vault = manager(&case, "swapper");
    let s = swap_index(&case);
    let (ata_setup, pool_setup) = (2, s - 1);
    assert_eq!(ixs[ata_setup].program_id, ASSOCIATED_TOKEN_PROGRAM_ID);
    assert!(STAKE_POOL_PROGRAM_IDS.contains(&ixs[pool_setup].program_id));
    let with = |index: usize, ix: Instruction| {
        let mut mutated = ixs.clone();
        mutated[index] = ix;
        verify(&case, &compile(payer, &mutated, &tables), &tables)
    };
    let scratch_mint = ixs[ata_setup].accounts[3].pubkey;
    let vault_key = vault.addresses.vault;

    with(ata_setup, ixs[ata_setup].clone()).unwrap();
    assert_eq!(
        with(
            ata_setup,
            create_ata_idempotent(
                payer,
                vault_key,
                Pubkey::new_unique(),
                TOKEN_2022_PROGRAM_ID,
            ),
        ),
        Err(VaultIntentError::Setup(
            "creates an account the route does not use"
        ))
    );
    let mut twice = ixs.clone();
    twice.insert(ata_setup, ixs[ata_setup].clone());
    assert_eq!(
        verify(&case, &compile(payer, &twice, &tables), &tables),
        Err(VaultIntentError::Setup("creates the same account twice"))
    );
    for leg in [
        vault.args.main_mint,
        vault.args.second_mint,
        vault.args.share_mint,
    ] {
        assert_eq!(
            with(
                ata_setup,
                create_ata_idempotent(payer, vault_key, leg, TOKEN_PROGRAM_ID)
            ),
            Err(VaultIntentError::Setup(
                "creates an account for a vault leg or share mint"
            ))
        );
    }
    for (funder, owner) in [
        (payer, Pubkey::new_unique()),
        (Pubkey::new_unique(), vault_key),
    ] {
        assert!(matches!(
            with(
                ata_setup,
                create_ata_idempotent(funder, owner, scratch_mint, TOKEN_PROGRAM_ID)
            ),
            Err(VaultIntentError::Account { .. })
        ));
    }
    assert_eq!(
        with(
            ata_setup,
            create_ata_idempotent(payer, vault_key, scratch_mint, Pubkey::new_unique())
        ),
        Err(VaultIntentError::Setup("token program is not SPL Token"))
    );

    let pool_update = |program: Pubkey, pool: Pubkey| {
        let mut ix = ixs[pool_setup].clone();
        ix.program_id = program;
        ix.accounts[0].pubkey = pool;
        ix.accounts[1].pubkey =
            Pubkey::find_program_address(&[pool.as_ref(), b"withdraw"], &program).0;
        ix
    };
    let pool = ixs[pool_setup].accounts[0].pubkey;
    with(pool_setup, pool_update(STAKE_POOL_PROGRAM_IDS[0], pool)).unwrap();
    assert_eq!(
        with(
            pool_setup,
            pool_update(STAKE_POOL_PROGRAM_IDS[1], Pubkey::new_unique())
        ),
        Err(VaultIntentError::Setup(
            "updates a stake pool the vault's routes do not pin"
        ))
    );
    assert_eq!(
        with(pool_setup, pool_update(Pubkey::new_unique(), pool)),
        Err(VaultIntentError::Setup(
            "unexpected instruction before the swap"
        ))
    );
    let mut wrong_authority = ixs[pool_setup].clone();
    wrong_authority.accounts[1].pubkey = Pubkey::new_unique();
    assert!(matches!(
        with(pool_setup, wrong_authority),
        Err(VaultIntentError::Account { .. })
    ));

    for setup in [ata_setup, pool_setup] {
        let mut after = ixs.clone();
        let moved = after.remove(setup);
        after.push(moved);
        assert!(matches!(
            verify(&case, &compile(payer, &after, &tables), &tables),
            Err(VaultIntentError::InstructionCount { .. })
        ));
    }
}

#[test]
fn key_repeated_in_static_keys_and_lookup_table_is_rejected() {
    let case = cases().into_iter().find(is_swap).unwrap();
    let (payer, ixs) = decoded(&case);
    let mut table = table(&case);
    table.addresses.push(payer);
    let index = u8::try_from(table.addresses.len() - 1).unwrap();
    let mut message = v0::Message::try_compile(
        &payer,
        &ixs,
        std::slice::from_ref(&table),
        Hash::new_from_array([9; 32]),
    )
    .unwrap();
    assert_eq!(message.account_keys[0], payer);
    message.address_table_lookups[0]
        .writable_indexes
        .push(index);
    assert_eq!(
        verify(&case, &encode(VersionedMessage::V0(message)), &[table]),
        Err(VaultIntentError::Malformed("duplicate account key"))
    );
}

#[test]
fn malformed_transactions_are_rejected() {
    let case = &cases()[0];
    let tables = [table(case)];
    let bytes = STANDARD.decode(served_tx(case)).unwrap();
    assert_eq!(
        verify(case, "%%", &tables),
        Err(VaultIntentError::InvalidBase64)
    );
    let mut trailing = bytes.clone();
    trailing.push(0);
    assert!(matches!(
        verify(case, &STANDARD.encode(trailing), &tables),
        Err(VaultIntentError::Malformed(_))
    ));
    for cut in [1, 64, 66, 100, bytes.len() - 1] {
        assert!(verify(case, &STANDARD.encode(&bytes[..cut]), &tables).is_err());
    }
    let mut version = bytes.clone();
    let message_start = 1 + 64 * usize::from(bytes[0]);
    version[message_start] = 0x81;
    assert_eq!(
        verify(case, &STANDARD.encode(version), &tables),
        Err(VaultIntentError::UnsupportedVersion(1))
    );
    for header in message_start + 1..message_start + 4 {
        let mut changed = bytes.clone();
        changed[header] ^= 1;
        assert!(verify(case, &STANDARD.encode(changed), &tables).is_err());
    }
    assert_eq!(
        served_lookup_table_keys(&served_tx(case)).unwrap(),
        vec![tables[0].key]
    );
}

fn unsigned_tx(signers: &[Pubkey], extra_keys: &[Pubkey], v0: bool) -> String {
    let mut bytes = vec![signers.len() as u8];
    bytes.extend(std::iter::repeat_n(0u8, 64 * signers.len()));
    if v0 {
        bytes.push(0x80);
    }
    bytes.extend([signers.len() as u8, 0, extra_keys.len() as u8]);
    bytes.push((signers.len() + extra_keys.len()) as u8);
    for key in signers.iter().chain(extra_keys) {
        bytes.extend_from_slice(key.as_ref());
    }
    bytes.extend([3u8; 32]);
    bytes.push(0);
    if v0 {
        bytes.push(0);
    }
    STANDARD.encode(bytes)
}

fn decoded_transaction(tx_base64: &str) -> VerifiedTransaction {
    ServedMessage::decode(tx_base64, &[]).unwrap().transaction
}

#[test]
fn signing_fills_only_the_signer_slot_for_v0_and_legacy() {
    use crate::orders::BytesSigner;
    use ed25519_dalek::{Signature, Verifier, VerifyingKey};

    let signer = BytesSigner::from_secret([4u8; 32]);
    let peer = BytesSigner::from_secret([5u8; 32]);
    let verify = |bytes: &[u8], slot: usize, signer: &BytesSigner| {
        let signature = Signature::from_bytes(
            bytes[1 + 64 * slot..1 + 64 * (slot + 1)]
                .try_into()
                .unwrap(),
        );
        VerifyingKey::from_bytes(&signer.pubkey_bytes())
            .unwrap()
            .verify(&bytes[129..], &signature)
            .unwrap();
    };
    for v0 in [true, false] {
        let tx = unsigned_tx(
            &[
                Pubkey::new_from_array(peer.pubkey_bytes()),
                Pubkey::new_from_array(signer.pubkey_bytes()),
            ],
            &[Pubkey::new_from_array([7u8; 32])],
            v0,
        );
        let peer_signed = decoded_transaction(&tx).sign(&peer).unwrap();
        let peer_bytes = STANDARD.decode(&peer_signed).unwrap();
        let signed = decoded_transaction(&peer_signed).sign(&signer).unwrap();
        let bytes = STANDARD.decode(&signed).unwrap();
        verify(&bytes, 0, &peer);
        verify(&bytes, 1, &signer);
        assert_eq!(&bytes[1..65], &peer_bytes[1..65], "peer slot untouched");
        assert_eq!(&bytes[129..], &peer_bytes[129..], "message untouched");
    }
}

#[test]
fn signing_rejects_a_transaction_that_does_not_require_the_signer() {
    let signer = crate::orders::BytesSigner::from_secret([4u8; 32]);
    let key = Pubkey::new_from_array(signer.pubkey_bytes());
    let tx = unsigned_tx(&[Pubkey::new_from_array([5u8; 32])], &[key], true);
    assert_eq!(
        decoded_transaction(&tx).sign(&signer),
        Err(VaultIntentError::SignerNotRequired(key))
    );
}

#[test]
fn recovery_stage_pins_main_valuation_and_hop_program() {
    let case = cases()
        .into_iter()
        .find(|c| c["swap"]["mode"] == "recovery")
        .unwrap();
    let (payer, ixs) = decoded(&case);
    let tables = [table(&case)];
    let request = swap_request(&case);
    let s = swap_index(&case);
    let prefix = swap_prefix(&case);
    let main = price_routes(&case).0;
    let tail = prefix - 2 - main.accounts(Pubkey::default(), 1).len();
    assert_eq!(&ixs[s].data[..3], &[76, 2, 1]);
    let check = |ixs: &[Instruction]| {
        verify_swap(
            &case,
            &request,
            &swap_quote(&case, compile(payer, ixs, &tables)),
            &tables,
        )
    };
    check(&ixs).unwrap();
    let (vault, routes, staging) = (
        manager(&case, "swapper"),
        price_routes(&case),
        staging_routes(&case),
    );
    let quote = swap_quote(&case, compile(payer, &ixs, &tables));
    for (shards, leg) in [([2], "second"), ([0], "staging")] {
        assert_eq!(
            verify_vault_swap(
                &VaultSwapIntent {
                    account: vault.test_account(fixture_slot(&case)),
                    ..swap_intent(&vault, &request, &quote, &routes, &staging, &shards, 1)
                },
                &tables,
                BOUNDS,
            )
            .map(|_| ()),
            Err(VaultIntentError::PriceSection(leg))
        );
    }
    for position in tail..=prefix {
        let mut changed = ixs.clone();
        changed[s]
            .accounts
            .push(AccountMeta::new(ixs[s].accounts[position].pubkey, false));
        changed[s].data[header_len(&case)] += 1;
        if position == tail {
            check(&changed).unwrap(); // MAIN custody is writable by design.
        } else {
            assert_eq!(
                check(&changed),
                Err(VaultIntentError::Route(
                    "route makes a read-only account writable"
                ))
            );
        }
    }
    let mut downgraded = ixs.clone();
    downgraded[s].data[1] = 0;
    assert!(check(&downgraded).is_err());
    let mut truncated = ixs.clone();
    truncated[s].accounts.truncate(tail + 1);
    assert!(check(&truncated).is_err());
}

/// The backend builds these; the buying wallet checks them, never the vault.
#[test]
fn recovery_unstage_reads_no_prices() {
    let case = &cases()[19];
    let tables = [table(case)];
    let vault = manager(case, "swapper");
    let mut request = swap_request(case);
    request.mode = VaultSwapMode::Recovery;
    request.direction = VaultSwapDirection::SecondToMain;
    let (payer, mut ixs) = decoded(case);
    let mut quote = swap_quote(case, String::new());
    quote.mode = VaultSwapMode::Recovery;
    let asset = VaultStagingAsset {
        mint: key(&case["staging"]["mint"]),
        token_program: ixs[swap_index(case)].accounts[8].pubkey,
    };
    let hop = VaultSwapHop {
        program: Pubkey::new_from_array([9; 32]),
        source: asset.vault_ata(&vault.addresses.vault),
        destination: vault.addresses.vault_main_ata,
        accounts: vec![
            AccountMeta::new_readonly(vault.addresses.vault, false),
            AccountMeta::new(asset.vault_ata(&vault.addresses.vault), false),
            AccountMeta::new(vault.addresses.vault_main_ata, false),
        ],
        data: vec![1],
        amount_offset: None,
    };
    let kind = VaultSwapKind::Staging {
        step: VaultStagingStep::Unstage,
        leg: VaultLeg::Main,
        asset,
        generation: num(&case["staging"]["generation"]),
    };
    let plan = VaultSwapPlan {
        amount_in: num(&case["staging"]["amount_in"]),
        minimum_out: NonZeroU64::new(num(&case["swap"]["minimum_out_amount"])),
        valid_until: num(&case["swap"]["valid_until"]),
        hops: vec![hop],
    };
    ixs.truncate(2);
    ixs.push(vault.swap(kind, &plan).unwrap());
    quote.tx_base64 = compile(payer, &ixs, &tables);
    verify_swap(case, &request, &quote, &tables).unwrap();
}

#[test]
fn served_vault_writer_buys_verify_for_the_wallet_holder() {
    let cases = serde_json::from_str::<Vec<Value>>(BUY_FIXTURE).unwrap();
    assert_eq!(cases.len(), 4);
    for case in &cases {
        let writer = manager(case, "writer");
        let to_sign = SponsoredTxToSignData {
            order_id: OrderId::from_hex(case["position"]["order_id"].as_str().unwrap()).unwrap(),
            tx_base64: served_tx(case),
            last_valid_block_height: 1,
            signature_deadline_at: std::time::UNIX_EPOCH,
        };
        let buy = VaultTradeTerms {
            taker_is_holder: true,
            ..terms(case)
        };
        let intent = |holder: Pubkey, terms: VaultTradeTerms| VaultOpenIntent::Buy {
            keeper: keeper(case),
            writer: &writer,
            holder,
            terms,
        };
        let holder = key(&case["holder"]);
        verify_vault_open(&to_sign, &intent(holder, buy), &[table(case)], BOUNDS)
            .unwrap_or_else(|error| panic!("buy rejected: {error}"));
        assert!(
            verify_vault_open(
                &to_sign,
                &intent(Pubkey::new_unique(), buy),
                &[table(case)],
                BOUNDS
            )
            .is_err()
        );
        assert!(
            verify_vault_open(
                &to_sign,
                &intent(holder, terms(case)),
                &[table(case)],
                BOUNDS
            )
            .is_err(),
            "a sell intent must not accept a served buy"
        );
    }
}

fn vault_buy(
    case: &Value,
    terms: VaultTradeTerms,
) -> Result<VerifiedTransaction, VaultIntentError> {
    let holder = manager(case, "holder");
    let writer = case["writer"].is_object().then(|| manager(case, "writer"));
    let to_sign = SponsoredTxToSignData {
        order_id: OrderId::from_hex(case["position"]["order_id"].as_str().unwrap()).unwrap(),
        tx_base64: served_tx(case),
        last_valid_block_height: 1,
        signature_deadline_at: std::time::UNIX_EPOCH,
    };
    let intent = match &writer {
        None => VaultOpenIntent::Purchase {
            keeper: keeper(case),
            holder: &holder,
            maker_owner: key(&case["maker_owner"]),
            maker_quote_signer: key(&case["position"]["quote_signer"]),
            terms,
        },
        Some(writer) => VaultOpenIntent::PurchaseFromVault {
            keeper: keeper(case),
            writer,
            holder: &holder,
            terms,
        },
    };
    verify_vault_open(&to_sign, &intent, &[table(case)], BOUNDS)
}

#[test]
fn backend_built_vault_buys_verify_and_bind_their_terms() {
    let cases = serde_json::from_str::<Vec<Value>>(VAULT_BUY_FIXTURE).unwrap();
    assert_eq!(cases.len(), 8);
    for case in &cases {
        let buy = VaultTradeTerms {
            taker_is_holder: true,
            ..terms(case)
        };
        vault_buy(case, buy).unwrap_or_else(|error| panic!("{} rejected: {error}", case["kind"]));
        assert!(
            vault_buy(
                case,
                VaultTradeTerms {
                    price: buy.price + 1,
                    ..buy
                }
            )
            .is_err()
        );
        assert!(matches!(
            vault_buy(case, terms(case)),
            Err(VaultIntentError::Intent(VaultChainError::InvalidInput(
                "taker_sell_unsupported"
            )))
        ));
        let mut stranger = case.clone();
        match case["kind"].as_str().unwrap() {
            "vault_taker_buy" => stranger["maker_owner"] = Pubkey::new_unique().to_string().into(),
            _ => stranger["writer"]["vault_id"] = hex::encode([0x77; 32]).into(),
        }
        assert!(vault_buy(&stranger, buy).is_err());
    }
}

/// Recovery (46) and closing (68) swaps that sell SECOND straight for MAIN.
#[test]
fn direct_recovery_and_closing_swaps_bind_every_account() {
    let case = cases()
        .into_iter()
        .find(|case| case["kind"] == "swap" && case["swap"]["direction"] == "second_to_main")
        .unwrap();
    let tables = [table(&case)];
    let vault = manager(&case, "swapper");
    let (main, second) = price_routes(&case);
    let (payer, served) = decoded(&case);
    let s = swap_index(&case);
    let plan = VaultSwapPlan {
        amount_in: num(&case["swap"]["amount"]),
        minimum_out: NonZeroU64::new(num(&case["swap"]["minimum_out_amount"])),
        valid_until: num(&case["swap"]["valid_until"]),
        hops: served_hops(
            served[s].data[header_len(&case) - 1],
            &served[s].data[header_len(&case)..],
            &served[s].accounts[swap_prefix(&case)..],
        )
        .unwrap(),
    };
    let recovery = |main_shard, second_shard| VaultSwapKind::Recovery {
        price_section: vault
            .price_section_on((&main, main_shard), (&second, second_shard))
            .unwrap(),
    };
    let (sold, closed) = (VaultSwapMode::Recovery, VaultSwapMode::Closing);
    for (mode, kind, opcode, accepted) in [
        (sold, recovery(0, 0), 46, true),
        (sold, recovery(1, 0), 46, true),
        (sold, recovery(0, 2), 46, false),
        (closed, VaultSwapKind::Closing, 68, true),
    ] {
        let prefix = kind.fixed_accounts()
            + match &kind {
                VaultSwapKind::Recovery { price_section } => price_section.len(),
                _ => 0,
            };
        let mut ixs = served.clone();
        ixs[s] = vault.swap(kind, &plan).unwrap();
        assert_eq!(ixs[s].data[0], opcode);
        let judge = |mode, ixs: &[Instruction]| {
            let mut request = swap_request(&case);
            request.mode = mode;
            let mut quote = swap_quote(&case, compile(payer, ixs, &tables));
            quote.mode = mode;
            verify_swap(&case, &request, &quote, &tables)
        };
        if !accepted {
            assert_eq!(
                judge(mode, &ixs),
                Err(VaultIntentError::PriceSection("second"))
            );
            continue;
        }
        judge(mode, &ixs).unwrap();
        for other in [sold, closed, VaultSwapMode::Rebalance] {
            assert_eq!(judge(other, &ixs).is_ok(), other == mode);
        }
        for position in 0..prefix {
            let mut replaced = ixs.clone();
            replaced[s].accounts[position].pubkey = Pubkey::new_from_array([0x55; 32]);
            assert!(judge(mode, &replaced).is_err(), "account {position}");
        }
    }
}

/// Opens with the right instructions in a transaction the venue must not serve.
#[test]
fn opens_of_the_wrong_wire_shape_match_the_shared_vectors() {
    let cases = cases();
    let mut rows = Vec::new();
    for kind in ["vault_taker", "vault_maker", "vault_to_vault"] {
        let index = cases.iter().position(|case| case["kind"] == kind).unwrap();
        let case = &cases[index];
        let (payer, ixs) = decoded(case);
        let served = table(case);
        let mut short = served.clone();
        short.addresses.truncate(1);
        let mut position = served.clone();
        position
            .addresses
            .push(ixs[ixs.len() - 3].accounts[2].pubkey);
        let legacy = encode(VersionedMessage::Legacy(Message::new_with_blockhash(
            &ixs,
            Some(&payer),
            &Hash::new_from_array([9; 32]),
        )));
        let compiled =
            |table: &AddressLookupTableAccount| compile(payer, &ixs, std::slice::from_ref(table));
        for (refusal, tx_base64, table) in [
            ("legacy", legacy, None),
            ("no_lookup_table", compile(payer, &ixs, &[]), None),
            ("too_large", compiled(&short), Some(short)),
            (
                "position_in_lookup_table",
                compiled(&position),
                Some(position),
            ),
        ] {
            // A fill fits the packet even without its table.
            if kind == "vault_maker" && refusal == "too_large" {
                continue;
            }
            let tables: Vec<_> = table.into_iter().collect();
            let error = verify(case, &tx_base64, &tables).unwrap_err();
            assert!(
                match refusal {
                    "legacy" => error == VaultIntentError::OpenRequiresVersionZero,
                    "no_lookup_table" => error == VaultIntentError::OpenRequiresLookupTable,
                    "too_large" =>
                        matches!(error, VaultIntentError::OpenTransactionTooLarge { .. }),
                    _ => matches!(error, VaultIntentError::OpenRequiresStaticAccount(_)),
                },
                "{kind} {refusal}: {error}"
            );
            rows.push(serde_json::json!({
                "case": index,
                "refusal": refusal,
                "wire_bytes": STANDARD.decode(&tx_base64).unwrap().len(),
                "lookup_tables": tables
                    .iter()
                    .map(|table| {
                        let addresses = table.addresses.iter().map(Pubkey::to_string);
                        serde_json::json!({
                            "key": table.key.to_string(),
                            "addresses": addresses.collect::<Vec<_>>(),
                        })
                    })
                    .collect::<Vec<_>>(),
                "tx_base64": tx_base64,
            }));
        }
    }
    crate::vectors_tests::check("vault_open_refusals.json", &rows.into());
}
