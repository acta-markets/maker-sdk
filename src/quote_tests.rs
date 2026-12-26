use super::*;

use crate::orders::{BytesSigner, verify_order_id_signature_bytes};
use crate::signing::{AsyncSignerLike, SigningFuture};
use crate::terms::{ChainTerms, Leg, LegKind, Payer, PositionType};
use crate::ws::types::MarketDescriptor;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

const PROGRAM: [u8; 32] =
    solana_pubkey::pubkey!("33Ezs5eoa16QyPW8wifnyz2nCyMEcq2crqkVBNjnTE8U").to_bytes();
const TAKER: [u8; 32] = [11u8; 32];

fn market() -> [u8; 32] {
    market_pda(
        &solana_pubkey::Pubkey::new_from_array(PROGRAM),
        &solana_pubkey::Pubkey::new_from_array([1u8; 32]),
        &solana_pubkey::Pubkey::new_from_array([2u8; 32]),
        2_000_000_000,
    )
    .to_bytes()
}

fn signer() -> BytesSigner {
    BytesSigner::from_secret([3u8; 32])
}

/// The taker writes a covered call, so it receives: prices are negative.
pub(crate) fn covered_call(strike: u64) -> Terms {
    Terms::physical(&[Leg::new(LegKind::Call, strike, -1)]).unwrap()
}

pub(crate) fn broadcast(terms: Terms, order_options: OrderOptions) -> RfqBroadcastMessage {
    RfqBroadcastMessage {
        rfq_id: Uuid::from_u128(42),
        market_descriptor: MarketDescriptor {
            program_id: crate::Address32::new(PROGRAM),
            market_pda: crate::Address32::new(market()),
            underlying_mint: crate::Address32::new([1u8; 32]),
            quote_mint: crate::Address32::new([2u8; 32]),
            expiry_ts: UNIX_EPOCH + Duration::from_secs(2_000_000_000),
        },
        terms,
        quantity: Quantity::new(5),
        expires_at: UNIX_EPOCH + Duration::from_secs(1_800_000_300),
        taker_owner: crate::Address32::new(TAKER),
        deal: crate::ws::types::RfqDeal::Regular,
        sent_at: std::time::UNIX_EPOCH,
        order_options,
    }
}

const EXPIRES_AT: u64 = 1_900_000_000;
const HANDOUT_END: u64 = EXPIRES_AT + 3_600;

fn standing_order() -> RfqBinding {
    let mut rfq = broadcast(covered_call(100), OrderOptions::Exact {});
    rfq.expires_at = UNIX_EPOCH + Duration::from_secs(EXPIRES_AT);
    rfq.deal = crate::ws::types::RfqDeal::StandingOrder {
        round: 2_940,
        pooled: true,
        handout_end: UNIX_EPOCH + Duration::from_secs(HANDOUT_END),
        allocations: Vec::new(),
    };
    RfqBinding::from_broadcast(&rfq, ONE_ATOM).expect("valid identities")
}

fn binding(strike: u64, alternatives: &[u64]) -> RfqBinding {
    let strikes = std::iter::once(strike)
        .chain(alternatives.iter().copied())
        .map(crate::types::ids::Strike::new)
        .collect();
    RfqBinding::from_broadcast(
        &broadcast(covered_call(strike), OrderOptions::Ladder { strikes }),
        ONE_ATOM,
    )
    .expect("valid identities")
}

/// Decimals at which one price atom is one quote atom, so a price of 1 still moves a premium.
const ONE_ATOM: crate::TokenDecimals = crate::TokenDecimals {
    underlying: crate::types::ids::Decimals(0),
    quote: crate::types::ids::Decimals(18),
};

/// Tests sign at the epoch, so any `valid_until` is in the future.
const NOW: QuoteExpiry = QuoteExpiry::from_unix_seconds(0);

const NO_WINDOW: QuoteWindow = QuoteWindow {
    min_quote_validity: Duration::ZERO,
    settlement_buffer: Duration::ZERO,
};

fn owner() -> crate::Address32 {
    crate::Address32::new(signer().pubkey_bytes())
}

fn quote_in(
    binding: &RfqBinding,
    window: QuoteWindow,
    price: SignedPrice,
    valid_until: QuoteExpiry,
    nonce: Nonce,
) -> QuoteBuilder<'_> {
    binding.quote(window, price, valid_until, nonce)
}

fn quote_on(
    binding: &RfqBinding,
    price: SignedPrice,
    valid_until: QuoteExpiry,
    nonce: Nonce,
) -> QuoteBuilder<'_> {
    quote_in(binding, NO_WINDOW, price, valid_until, nonce)
}

#[test]
fn wire_valid_until_is_the_value_that_was_signed() {
    let fractional = SystemTime::UNIX_EPOCH + Duration::from_millis(1_800_000_000_700);
    let expiry = QuoteExpiry::from_system_time(fractional).expect("in range");
    let signer = signer();
    let builder_binding = binding(100, &[]);
    let builder = quote_on(
        &builder_binding,
        SignedPrice(-1_000),
        expiry,
        Nonce::new(77),
    );

    let args = builder.preimage_args_at(NOW, owner()).expect("resolves");
    let quote = builder.sign_at(NOW, owner(), &signer).expect("signs");

    let json: serde_json::Value =
        serde_json::from_str(&serde_json::to_string(&quote).expect("serializes")).expect("json");
    let on_the_wire = json["valid_until"].as_u64().expect("integer seconds");

    assert_eq!(args.valid_until, on_the_wire);
    assert_eq!(on_the_wire, 1_800_000_000);
}

#[test]
fn order_id_recomputes_from_the_transmitted_message() {
    let signer = signer();
    let bind = binding(100, &[]);
    let quote = quote_on(
        &bind,
        SignedPrice(-2_500),
        QuoteExpiry::from_unix_seconds(1_800_000_123),
        Nonce::new(9),
    )
    .sign_at(NOW, owner(), &signer)
    .expect("signs");

    let decoded: QuoteMessage =
        serde_json::from_str(&serde_json::to_string(&quote).expect("serializes")).expect("decodes");

    let server_view = OrderPreimageArgs {
        program_id: PROGRAM,
        is_taker_buy: false,
        terms: ChainTerms::physical(false, decoded.terms.legs()[0].strike.value()),
        market: market(),
        quantity: 5,
        gross_price: decoded.price.0.unsigned_abs(),
        valid_until: decoded.valid_until.as_unix_seconds(),
        maker: signer.pubkey_bytes(),
        taker: TAKER,
        nonce: decoded.nonce.value(),
    };

    assert_eq!(compute_order_id(&server_view), *decoded.order_id.as_bytes());
}

#[test]
fn signature_verifies_against_the_order_id() {
    let signer = signer();
    let bind = binding(100, &[]);
    let quote = quote_on(
        &bind,
        SignedPrice(-1),
        QuoteExpiry::from_unix_seconds(1_800_000_000),
        Nonce::new(1),
    )
    .sign_at(NOW, owner(), &signer)
    .expect("signs");

    let signature = crate::wire::decode_base58_64(&quote.signature).expect("base58 signature");
    verify_order_id_signature_bytes(
        quote.order_id.as_bytes(),
        &signature,
        &signer.pubkey_bytes(),
    )
    .expect("signature matches");
}

#[test]
fn alternative_terms_from_order_options_are_accepted() {
    let bind = binding(100, &[110, 120]);
    assert_eq!(
        bind.offered_terms(),
        &[covered_call(100), covered_call(110), covered_call(120)]
    );

    let quote = quote_on(
        &bind,
        SignedPrice(-1),
        QuoteExpiry::from_unix_seconds(1_800_000_000),
        Nonce::new(1),
    )
    .terms(covered_call(120))
    .sign_at(NOW, owner(), &signer())
    .expect("signs");

    assert_eq!(quote.terms, covered_call(120));
}

#[test]
fn terms_the_rfq_did_not_offer_are_refused_locally() {
    let bind = binding(100, &[110]);
    let error = quote_on(
        &bind,
        SignedPrice(-1),
        QuoteExpiry::from_unix_seconds(1_800_000_000),
        Nonce::new(1),
    )
    .terms(covered_call(999))
    .sign_at(NOW, owner(), &signer())
    .expect_err("unlisted strike");

    assert!(matches!(
        error,
        QuoteBuildError::TermsNotOffered { requested, .. } if requested == covered_call(999)
    ));
}

#[test]
fn valid_until_must_sit_between_the_venue_floor_and_market_expiry() {
    let bind = binding(100, &[]);
    let market_expiry = QuoteExpiry::from_unix_seconds(2_000_000_000);
    assert_eq!(bind.market_expiry(), market_expiry);
    let floor = QuoteWindow {
        min_quote_validity: Duration::from_secs(1_800_000_000),
        settlement_buffer: Duration::ZERO,
    };
    let at = |valid_until| {
        quote_in(
            &bind,
            floor,
            SignedPrice(-1),
            QuoteExpiry::from_unix_seconds(valid_until),
            Nonce::new(1),
        )
        .preimage_args_at(NOW, owner())
    };
    assert!(at(2_000_000_000).is_ok());
    assert!(at(1_800_000_000).is_ok());
    assert!(matches!(
        at(2_000_000_001),
        Err(QuoteBuildError::ValidUntilAfterMarketExpiry { .. })
    ));
    assert!(matches!(
        at(1_799_999_999),
        Err(QuoteBuildError::ValidUntilTooSoon { .. })
    ));
}

#[cfg(feature = "http")]
fn venue() -> crate::http::Venue {
    crate::http::Venue {
        program_id: crate::Address32::new(PROGRAM),

        min_quote_validity_seconds: 5,
        settlement_buffer_seconds: 30,
        quote_refresh_lead_seconds: 3,
        min_rfq_timeout_seconds: 1,
        max_rfq_timeout_seconds: 60,
        signature_timeout_seconds: 10,
        max_quotes_per_rfq: 0,
        max_active_rfqs_per_taker: 0,
        pre_expiry_cutoff_seconds: 0,
        max_page_size: crate::paging::MAX_PAGE_SIZE,
        max_batch_quotes: 50,
    }
}

#[cfg(feature = "http")]
#[test]
fn venue_sets_the_floor_and_checks_the_settlement_buffer() {
    let venue = venue();
    let now = QuoteExpiry::after(Duration::ZERO)
        .expect("clock after epoch")
        .as_unix_seconds();
    let bind = binding(100, &[]);
    let quote = |after: u64| {
        bind.quote(
            &venue,
            SignedPrice(-1),
            QuoteExpiry::from_unix_seconds(now + after),
            Nonce::new(1),
        )
    };
    assert!(matches!(
        quote(4).preimage_args(owner()),
        Err(QuoteBuildError::ValidUntilTooSoon { .. })
    ));
    assert!(matches!(
        quote(20).preimage_args(owner()),
        Err(QuoteBuildError::ValidUntilWithinSettlementBuffer { .. })
    ));
    assert!(quote(60).sign(owner(), &signer()).is_ok());
}

/// A builder made once and signed later checks the window against the clock at signing.
#[test]
fn the_quote_window_applies_at_the_signing_clock() {
    let bind = binding(100, &[]);
    let builder = quote_in(
        &bind,
        QuoteWindow {
            min_quote_validity: Duration::from_secs(5),
            settlement_buffer: Duration::from_secs(30),
        },
        SignedPrice(-1),
        QuoteExpiry::from_unix_seconds(1_800_000_060),
        Nonce::new(1),
    );
    let at = |now| {
        builder
            .resolve(QuoteExpiry::from_unix_seconds(now), owner())
            .map(|_| ())
    };
    assert!(at(1_800_000_000).is_ok());
    assert!(matches!(
        at(1_800_000_030),
        Err(QuoteBuildError::ValidUntilWithinSettlementBuffer { .. })
    ));
    assert!(matches!(
        at(1_800_000_056),
        Err(QuoteBuildError::ValidUntilTooSoon { .. })
    ));
}

#[test]
fn a_malformed_identity_names_its_field() {
    let rfq = broadcast(covered_call(100), OrderOptions::Exact {});
    let mut json = serde_json::to_value(rfq).expect("fixture");
    json["taker_owner"] = serde_json::json!("not-base58-!!");
    assert!(serde_json::from_value::<crate::ws::types::RfqBroadcastMessage>(json).is_err());
}

#[test]
fn a_replacement_carries_the_same_signed_identity() {
    let signer = signer();
    let bind = binding(100, &[]);
    let builder = quote_on(
        &bind,
        SignedPrice(-3),
        QuoteExpiry::from_unix_seconds(1_800_000_000),
        Nonce::new(4),
    );

    let quote = builder.sign_at(NOW, owner(), &signer).expect("signs");
    let old = OrderId::new([1u8; 32]);
    let replacement = builder
        .sign_at(NOW, owner(), &signer)
        .expect("signs")
        .into_replacement(old);

    assert_eq!(replacement.replaced_order_id, old);
    assert_eq!(replacement.order_id, quote.order_id);
    assert_eq!(replacement.valid_until, quote.valid_until);
    assert_eq!(replacement.signature, quote.signature);
}

struct RemoteSigner(BytesSigner);

impl AsyncSignerLike for RemoteSigner {
    fn pubkey_bytes(&self) -> [u8; 32] {
        self.0.pubkey_bytes()
    }

    fn sign_message<'a>(&'a self, message: &'a [u8]) -> SigningFuture<'a> {
        Box::pin(async move { Ok(self.0.sign_message(message)) })
    }
}

#[tokio::test]
async fn a_remote_signer_can_produce_a_quote_and_a_replacement() {
    let remote = RemoteSigner(signer());
    let bind = binding(100, &[]);
    let builder = quote_on(
        &bind,
        SignedPrice(-11),
        QuoteExpiry::from_unix_seconds(1_999_999_999),
        Nonce::new(5),
    );

    let quote = builder
        .sign_with_async_signer(owner(), &remote)
        .await
        .expect("remote signs");

    assert_eq!(
        quote.order_id,
        builder
            .sign_at(NOW, owner(), &signer())
            .expect("signs")
            .order_id
    );

    let old = OrderId::new([2u8; 32]);
    let replacement = quote.clone().into_replacement(old);
    assert_eq!(replacement.replaced_order_id, old);
    assert_eq!(replacement.order_id, quote.order_id);
    assert_eq!(replacement.signature, quote.signature);
    assert_eq!(replacement.valid_until, quote.valid_until);
}

#[test]
fn delegated_signer_puts_the_maker_owner_in_the_preimage() {
    let signer = signer();
    let delegated = crate::Address32::new([13u8; 32]);
    let bind = binding(100, &[]);
    let builder = quote_on(
        &bind,
        SignedPrice(-2_500),
        QuoteExpiry::from_unix_seconds(1_800_000_123),
        Nonce::new(9),
    );

    let quote = builder.sign_at(NOW, delegated, &signer).expect("signs");

    let server_view = OrderPreimageArgs {
        program_id: PROGRAM,
        is_taker_buy: false,
        terms: ChainTerms::physical(false, quote.terms.legs()[0].strike.value()),
        market: market(),
        quantity: 5,
        gross_price: quote.price.0.unsigned_abs(),
        valid_until: quote.valid_until.as_unix_seconds(),
        maker: *delegated.as_bytes(),
        taker: TAKER,
        nonce: quote.nonce.value(),
    };
    assert_eq!(compute_order_id(&server_view), *quote.order_id.as_bytes());
    assert_ne!(
        quote.order_id,
        builder
            .sign_at(NOW, owner(), &signer)
            .expect("signs")
            .order_id
    );

    let args = builder.preimage_args_at(NOW, delegated).expect("preimage");
    assert_eq!(compute_order_id(&args), *quote.order_id.as_bytes());

    let signature = crate::wire::decode_base58_64(&quote.signature).expect("base58 signature");
    verify_order_id_signature_bytes(
        quote.order_id.as_bytes(),
        &signature,
        &signer.pubkey_bytes(),
    )
    .expect("signature matches the delegated key");
}

#[tokio::test]
async fn delegated_async_signer_matches_the_local_path() {
    let remote = RemoteSigner(signer());
    let delegated = crate::Address32::new([13u8; 32]);
    let bind = binding(100, &[]);
    let builder = quote_on(
        &bind,
        SignedPrice(-11),
        QuoteExpiry::from_unix_seconds(1_999_999_999),
        Nonce::new(5),
    );

    let quote = builder
        .sign_with_async_signer(delegated, &remote)
        .await
        .expect("remote signs");
    assert_eq!(
        quote.order_id,
        builder
            .sign_at(NOW, delegated, &signer())
            .expect("signs")
            .order_id
    );
}

#[test]
fn put_binding_requires_the_locally_selected_program() {
    let custom_program = [4; 32];
    let mut rfq = broadcast(covered_call(100), OrderOptions::Exact {});
    rfq.market_descriptor.program_id = crate::Address32::new(custom_program);
    rfq.terms = Terms::physical(&[Leg::new(LegKind::Put, 100, -1)]).unwrap();
    let pda = solana_pubkey::Pubkey::find_program_address(
        &[
            b"market",
            &[1; 32],
            &[2; 32],
            &2_000_000_000u64.to_le_bytes(),
        ],
        &solana_pubkey::Pubkey::new_from_array(custom_program),
    )
    .0
    .to_bytes();
    rfq.market_descriptor.market_pda = crate::Address32::new(pda);
    assert!(matches!(
        RfqBinding::from_broadcast(&rfq, ONE_ATOM),
        Err(QuoteBuildError::MarketBinding(_))
    ));
    let binding = RfqBinding::from_broadcast_for_program(&rfq, custom_program, ONE_ATOM)
        .expect("configured deployment");
    let preimage = quote_on(
        &binding,
        SignedPrice(-1),
        QuoteExpiry::from_unix_seconds(1_800_000_000),
        Nonce::new(1),
    )
    .preimage_args_at(NOW, owner())
    .expect("preimage");
    assert_eq!(preimage.program_id, custom_program);
    assert_eq!(preimage.market, pda);
    assert_eq!(preimage.terms.position_type(), PositionType::CashSecuredPut);
    rfq.market_descriptor.expiry_ts += Duration::from_millis(1);
    assert!(RfqBinding::from_broadcast_for_program(&rfq, custom_program, ONE_ATOM).is_err());
}

#[test]
fn broadcast_binding_rejects_descriptor_substitution() {
    let valid = broadcast(covered_call(100), OrderOptions::Exact {});
    assert!(RfqBinding::from_broadcast(&valid, ONE_ATOM).is_ok());
    for field in ["program", "market", "underlying", "quote", "expiry"] {
        let mut rfq = valid.clone();
        match field {
            "program" => rfq.market_descriptor.program_id = crate::Address32::new([4; 32]),
            "market" => rfq.market_descriptor.market_pda = crate::Address32::new([4; 32]),
            "underlying" => rfq.market_descriptor.underlying_mint = crate::Address32::new([4; 32]),
            "quote" => rfq.market_descriptor.quote_mint = crate::Address32::new([4; 32]),
            "expiry" => rfq.market_descriptor.expiry_ts += Duration::from_secs(1),
            _ => unreachable!(),
        }
        assert!(
            RfqBinding::from_broadcast(&rfq, ONE_ATOM).is_err(),
            "accepted substituted {field}"
        );
    }
}

const K: u64 = 1_000_000_000;

/// A taker selling an iron condor for a credit: the maker holds the negated legs and pays.
#[test]
fn a_package_quote_signs_the_structure_layout_from_the_price_sign() {
    let condor = Terms::cash(&[
        Leg::new(LegKind::Put, 80 * K, 1),
        Leg::new(LegKind::Put, 90 * K, -1),
        Leg::new(LegKind::Call, 110 * K, -1),
        Leg::new(LegKind::Call, 120 * K, 1),
    ])
    .unwrap();
    let mut rfq = broadcast(condor, OrderOptions::Exact {});
    let binding = RfqBinding::from_broadcast(&rfq, ONE_ATOM).expect("exact package");
    assert_eq!(binding.offered_terms(), &[condor]);
    let builder = quote_on(
        &binding,
        SignedPrice(-(3 * K as i64)),
        QuoteExpiry::from_unix_seconds(1_800_000_000),
        Nonce::new(4),
    );
    let args = builder.preimage_args_at(NOW, owner()).unwrap();
    assert!(!args.is_taker_buy);
    assert_eq!(args.terms.position_type(), PositionType::Structure);
    assert_eq!(args.terms.payer(), Payer::Holder);
    assert_eq!(args.terms.side(true).unwrap(), condor.negate());
    assert_eq!(args.gross_price, 3 * K);
    assert_eq!(crate::orders::build_order_preimage(&args).len(), 224);
    let quote = builder.sign_at(NOW, owner(), &signer()).unwrap();
    assert_eq!(quote.order_id.as_bytes(), &compute_order_id(&args));
    assert_eq!(
        (quote.terms, quote.price),
        (condor, SignedPrice(-(3 * K as i64)))
    );
    // A payer that cannot gain more than it pays is refused before signing.
    assert!(matches!(
        quote_on(
            &binding,
            SignedPrice(10 * K as i64),
            QuoteExpiry::from_unix_seconds(1_800_000_000),
            Nonce::new(4)
        )
        .sign_at(NOW, owner(), &signer()),
        Err(QuoteBuildError::Terms(TermsError::Premium))
    ));
    // A package is quoted exactly as requested.
    rfq.order_options = OrderOptions::Ladder {
        strikes: vec![crate::types::ids::Strike::new(100 * K)],
    };
    assert!(RfqBinding::from_broadcast(&rfq, ONE_ATOM).is_err());
}

/// A taker protecting its underlying with a zero-cost collar: the taker writes and pays zero.
#[test]
fn a_collar_binds_the_call_market_and_the_underlying_collateral() {
    let collar = Terms::physical(&[
        Leg::new(LegKind::Put, 90 * K, 1),
        Leg::new(LegKind::Call, 120 * K, -1),
    ])
    .unwrap();
    let binding = RfqBinding::from_broadcast(&broadcast(collar, OrderOptions::Exact {}), ONE_ATOM)
        .expect("collar");
    let args = quote_on(
        &binding,
        SignedPrice(0),
        QuoteExpiry::from_unix_seconds(1_800_000_000),
        Nonce::new(1),
    )
    .preimage_args_at(NOW, owner())
    .unwrap();
    assert_eq!(
        (args.terms.position_type(), args.terms.payer()),
        (PositionType::Collar, Payer::Writer)
    );
    assert!(!args.is_taker_buy);
}

#[test]
fn a_bought_option_ladder_quotes_any_listed_strike_with_a_positive_price() {
    let call = |strike| Terms::physical(&[Leg::new(LegKind::Call, strike, 1)]).unwrap();
    let ladder = |strikes: &[u64]| OrderOptions::Ladder {
        strikes: strikes
            .iter()
            .copied()
            .map(crate::types::ids::Strike::new)
            .collect(),
    };
    let rfq = broadcast(call(100), ladder(&[100, 110]));
    let binding = RfqBinding::from_broadcast(&rfq, ONE_ATOM).expect("ladder");
    let args = quote_on(
        &binding,
        SignedPrice(7),
        QuoteExpiry::from_unix_seconds(1_800_000_000),
        Nonce::new(1),
    )
    .terms(call(110))
    .preimage_args_at(NOW, owner())
    .unwrap();
    assert!(args.is_taker_buy);
    assert_eq!((args.terms.strike(), args.gross_price), (110, 7));
    assert!(matches!(
        quote_on(
            &binding,
            SignedPrice(-7),
            QuoteExpiry::from_unix_seconds(1_800_000_000),
            Nonce::new(1)
        )
        .sign_at(NOW, owner(), &signer()),
        Err(QuoteBuildError::Terms(TermsError::PriceSign))
    ));
    for wrong in [ladder(&[110, 100]), ladder(&[]), ladder(&[100, 0])] {
        let mut wrong_rfq = rfq.clone();
        wrong_rfq.order_options = wrong;
        assert!(RfqBinding::from_broadcast(&wrong_rfq, ONE_ATOM).is_err());
    }
}

#[test]
fn a_premium_that_rounds_to_zero_atoms_is_refused_before_signing() {
    use crate::types::ids::Decimals;
    let six = crate::TokenDecimals {
        underlying: Decimals(0),
        quote: Decimals(6),
    };
    let bind =
        RfqBinding::from_broadcast(&broadcast(covered_call(100), OrderOptions::Exact {}), six)
            .unwrap();
    assert_eq!(bind.decimals(), six);
    let quote = |price| {
        quote_on(
            &bind,
            SignedPrice(price),
            QuoteExpiry::from_unix_seconds(1),
            Nonce::new(1),
        )
        .sign_at(NOW, owner(), &signer())
    };
    assert!(matches!(
        quote(-1),
        Err(QuoteBuildError::PremiumRoundsToZero { .. })
    ));
    let ok = quote(-1_000_000_000);
    assert!(ok.is_ok(), "{ok:?}");
}

/// The server takes a standing-order auction quote by `expires_at`, so it has to outlive it.
#[test]
fn standing_order_quote_outlives_expires_at() {
    let bind = standing_order();
    let quote = |valid_until: u64| {
        quote_on(
            &bind,
            SignedPrice(-1),
            QuoteExpiry::from_unix_seconds(valid_until),
            Nonce::new(1),
        )
    };
    assert!(matches!(
        quote(EXPIRES_AT).preimage_args_at(NOW, owner()),
        Err(QuoteBuildError::ValidUntilWithinSettlementBuffer { .. })
    ));
    assert!(quote(EXPIRES_AT + 1).preimage_args_at(NOW, owner()).is_ok());
}

/// The program and the server reject a standing-order auction quote valid after `handout_end`.
#[test]
fn standing_order_quote_ends_by_handout_end() {
    let quote = |bind: &RfqBinding, valid_until: u64| {
        quote_on(
            bind,
            SignedPrice(-1),
            QuoteExpiry::from_unix_seconds(valid_until),
            Nonce::new(1),
        )
        .preimage_args_at(NOW, owner())
    };
    let bind = standing_order();
    assert!(quote(&bind, HANDOUT_END).is_ok());
    assert!(matches!(
        quote(&bind, HANDOUT_END + 1),
        Err(QuoteBuildError::ValidUntilAfterHandoutEnd { .. })
    ));
}

/// At `expires_at` the quote must still be out of the settlement buffer.
#[cfg(feature = "http")]
#[test]
fn standing_order_quote_outlives_expires_at_by_the_settlement_buffer() {
    let bind = standing_order();
    let quote = |valid_until: u64| {
        bind.quote(
            &venue(),
            SignedPrice(-1),
            QuoteExpiry::from_unix_seconds(valid_until),
            Nonce::new(1),
        )
    };
    assert!(matches!(
        quote(EXPIRES_AT + 30).preimage_args_at(NOW, owner()),
        Err(QuoteBuildError::ValidUntilWithinSettlementBuffer { .. })
    ));
    assert!(
        quote(EXPIRES_AT + 31)
            .preimage_args_at(NOW, owner())
            .is_ok()
    );
}

/// Full quotes, from the wire RFQ to the signed `Quote`.
#[test]
fn quotes_match_the_shared_vectors() {
    const UNIT: u64 = 1_000_000_000;
    let decimals = crate::TokenDecimals {
        underlying: crate::types::ids::Decimals(9),
        quote: crate::types::ids::Decimals(6),
    };
    let window = QuoteWindow {
        min_quote_validity: Duration::from_secs(5),
        settlement_buffer: Duration::from_secs(30),
    };
    let rfq = |terms, options| {
        let mut rfq = broadcast(terms, options);
        rfq.quantity = Quantity::new(1_234_567);
        rfq
    };
    let ladder = || OrderOptions::Ladder {
        strikes: [100, 110, 120]
            .map(|strike| crate::types::ids::Strike::new(strike * UNIT))
            .into(),
    };
    let call = |strike| covered_call(strike * UNIT);
    let long_put = Terms::physical(&[Leg::new(LegKind::Put, 80 * UNIT, 1)]).unwrap();
    let spread = Terms::cash(&[
        Leg::new(LegKind::Call, 100 * UNIT, -1),
        Leg::new(LegKind::Call, 120 * UNIT, 1),
    ])
    .unwrap();
    let now = 1_800_000_000;
    let mut auction = rfq(call(100), OrderOptions::Exact {});
    auction.expires_at = UNIX_EPOCH + Duration::from_secs(now + 300);
    auction.deal = crate::ws::types::RfqDeal::StandingOrder {
        round: 2_940,
        pooled: true,
        handout_end: UNIX_EPOCH + Duration::from_secs(now + 900),
        allocations: Vec::new(),
    };
    let ladder_rfq = rfq(call(100), ladder());
    let price = -5_123_456_789;
    let rows = [
        ("second_strike", &ladder_rfq, call(110), price, now + 60),
        ("requested_strike", &ladder_rfq, call(100), price, now + 60),
        (
            "taker_buys_a_put",
            &rfq(long_put, OrderOptions::Exact {}),
            long_put,
            3_000_000_007,
            now + 31,
        ),
        (
            "taker_writes_a_spread",
            &rfq(spread, OrderOptions::Exact {}),
            spread,
            -7_000_000_001,
            now + 60,
        ),
        ("auction", &auction, call(100), price, now + 900),
        ("unoffered_strike", &ladder_rfq, call(130), price, now + 60),
        ("wrong_sign", &ladder_rfq, call(100), 1, now + 60),
        ("premium_of_zero", &ladder_rfq, call(100), -1, now + 60),
        ("too_soon", &ladder_rfq, call(100), price, now + 4),
        ("settlement_buffer", &ladder_rfq, call(100), price, now + 30),
        (
            "after_the_market",
            &ladder_rfq,
            call(100),
            price,
            2_000_000_001,
        ),
        (
            "auction_settlement_buffer",
            &auction,
            call(100),
            price,
            now + 330,
        ),
        ("after_the_handout", &auction, call(100), price, now + 901),
    ];
    let maker_owner = crate::Address32::new([9; 32]);
    let vectors: serde_json::Value = rows
        .into_iter()
        .enumerate()
        .map(|(index, (name, rfq, terms, price, valid_until))| {
            let nonce = u64::MAX - index as u64;
            let quote = RfqBinding::from_broadcast(rfq, decimals)
                .unwrap()
                .quote(
                    window,
                    SignedPrice(price),
                    QuoteExpiry::from_unix_seconds(valid_until),
                    Nonce::new(nonce),
                )
                .terms(terms)
                .sign_at(QuoteExpiry::from_unix_seconds(now), maker_owner, &signer());
            assert_eq!(quote.is_ok(), index < 5, "{name}: {quote:?}");
            serde_json::json!({
                "name": name,
                "rfq": rfq,
                "underlying_decimals": decimals.underlying,
                "quote_decimals": decimals.quote,
                "min_quote_validity_seconds": window.min_quote_validity.as_secs(),
                "settlement_buffer_seconds": window.settlement_buffer.as_secs(),
                "now": now,
                "terms": terms,
                "price": price.to_string(),
                "valid_until": valid_until,
                "nonce": nonce.to_string(),
                "maker_owner": maker_owner,
                "signer_seed": hex::encode([3; 32]),
                "quote": quote.ok(),
            })
        })
        .collect();
    crate::vectors_tests::check("quote_vectors.json", &vectors);
}
