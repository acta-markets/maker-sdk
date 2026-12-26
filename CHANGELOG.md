# Changelog

Versions such as `0.18.2` are the Rust crate. The Python and Go SDKs have their own versions.

## Python 0.1.0 and Go 0.1.0 - 2026-12-26

First release of the SDKs in `python/` (Python 3.11 or later) and `go/` (Go 1.26 or later). Both speak venue protocol `1.0.0` and have:

- Sessions for a maker, for a maker's positions and limits, and for a vault operator. They log in, read the current state and reconnect.
- Checks of an RFQ, signed quotes, and the collateral, fee and price limits of a package.
- Types for the venue's messages and requests, and a client for its HTTP data.
- Instructions to deposit, withdraw, change the quote-signing key and exercise a physical option, and a function to send them.
- For a vault: checks of the trades and swaps that the venue builds before the operator signs them, and the processing of deposits and withdrawals.

The README of each SDK lists what only the Rust SDK has.

## 0.18.2 - 2026-12-26

- `CapitalCycle` prices equity from Pyth shards 0 and 1. Each mint uses the first shard with recent prices. Before, it read only shard 0, so it could not price a vault whose feeds are updated on shard 1, as most are on devnet. `CapitalCycle::with_price_shards` sets other shards.
- `VaultOperatorClient` becomes `Ready` for a governance key that is not the vault's delegate. The server refuses the maker reads to such a key. Before, the session reconnected forever.
- `verify_vault_swap` accepts the second half of a staged recovery swap. Before, it looked for price accounts that this half does not carry, and refused it.
- `ReferralCode` implements `FromStr`.
- The documentation of `VaultSwapIntent::min_staged_output` says that one number covers every staging mint. Pass the route of one staging mint per call when their units differ in value.
- The repository is now `https://github.com/acta-markets/maker-sdk`. It also has the Python and Go SDKs.

## 0.18.1 - 2026-12-22

- `build_settle_position_ix` and `settle_position_sequence` settle a position a standing order wrote (position flag bit 3); before, they returned `InvalidAccountData`.
- `Terms::fee` computes a single option's premium fee on the whole premium, as the program does, not per unit. The fee can differ by an atom from 0.18.0.
- `liquidate_position` appends the GlobalConfig PDA as the last account; the program refuses a vault liquidation while the protocol is paused.

## 0.18.0 - 2026-12-21

- Breaking: `VaultSwapIntent` takes `min_staged_output`, the least staging-mint output a stage may fill. `verify_vault_swap` checks a stage against it, and refuses a stage when it is 0; before, a stage skipped the floor. `curator::backend_swap` passes 0, so a backend quote that stages is refused.

## 0.17.0 - 2026-12-15

- Breaking: the vault delegate has no permission bits (contract 80fff04c). Governance or the primary delegate can do every vault operation; only the primary delegate signs quotes. `VaultDelegatePermissions` is removed, and `VaultAuthSuccessData` and `VaultAccount` have no `permissions` / `delegate_permissions`.
- Breaking: `VaultOperatorClient::permissions`, `can_maker`, `can_taker` and `can_write_buys` are replaced by `is_authorized` (the session is ready and authenticated). `VaultRequestError::SideNotPermitted` is removed. A vault session always reads the maker streams.
- Breaking (chain): `set_delegate(delegate)` sends 32 bytes of args (`SetVaultDelegate` 47) and rejects the default key. The program accepts it from governance only, in an Idle cycle.

## 0.16.1 - 2026-12-14

- `Terms::fee` rounds the premium fee and the volume fee up, as the program does since contract d90ebf1f (`acta-price` `compute_fee`). Previews can be 1 atom higher in fee and 1 atom lower in net premium than in 0.16.0.

## 0.16.0 - 2026-12-13

- Breaking (chain): the vault opens use the contract's six open instructions. A single and a structure share one opcode, and the data length tells them apart: `OpenPositionForVaultWriter` 41, `OpenPositionForVaultHolder` 42, `OpenPositionForVaultTakerBuy` 82, `OpenPositionBetweenVaults` 61. Opcodes 78, 79, 80, 83, 84 and 85 are retired. `open_position_with_vault_holder` sends 61 with side byte 0, and `open_position_from_vault` sends 61 with side byte 1 (was 84/85).
- Breaking (wire): the deal type `accumulator` is `standing_order`: `RfqDeal::Accumulator` is `RfqDeal::StandingOrder`, `AccumulatorAllocation` is `StandingOrderAllocation`. Field names are unchanged.
- Breaking (wire): `RfqDeal::StandingOrder` has no `window_end`. It has `round`, the asset round of the auction, and `pooled`: `true` for the pooled auction of a round, `false` for the instant auction of one order. The RFQ's `taker_owner` is the round's `StandingOrderSchedule` PDA. The server selects the best quote by the RFQ's `expires_at`, so the settlement-buffer check of a standing-order quote starts at `expires_at`.
- Breaking: `RfqDeal::StandingOrder` has `handout_end`, the end of the program's auction window (unix seconds, always sent). A quote on it is rejected with `QuoteBuildError::ValidUntilAfterHandoutEnd` when `valid_until` is after `handout_end`.
- The example `vault_accumulator_quote` is now `vault_standing_order_quote`; it quotes until `handout_end`. Docs say "standing-order auction".
- `PositionOpenedEvent.flags` documents bit 3, `ORDER_WRITER`: a standing order writes.
- Vault wind-down (contract 41ad9ac2): `next_step` and `next_action` treat `VaultSafety::EmergencyUnwind` like `Closing`. Deposits are refunded at any phase, and `FinalizeShutdown` (69) is due once `closing_started_at + capital_fallback_delay_secs` has passed. `start_shutdown` (67) and `VaultSwapKind::Closing` (68) document account 0 as `authority`: governance, or cold for a forced unwind. The SDK never built the retired opcodes 51-54.

## 0.15.0 - 2026-12-10

- Breaking: wire is in legs: `terms::Terms { settlement, legs }` replaces `OptionTerms`, spreads, `side`.
- Breaking: `Subscribe.shapes` / market `shapes` (`ShapeSet`) replace `products`; `TakerBuyRfqs` removed.
- Breaking: one market per pair and expiry; `MarketInfo.position_types` replaces `is_put`.
- Breaking: positions nest `side: PositionSide` and `state: PositionState` (tag `type`); `premium_atoms` replaces `total_premium`.
- Breaking: `PositionSettlement.received` replaces holder/writer amounts; `Spread*` error codes are `Package*`.
- Breaking: quote prices are `SignedPrice`; `QuoteOutcome::is_terminal` → `is_final` + `needs_reconcile`.
- Breaking: chain `PositionType` enum in `ChainTerms`; `SettleStructureEvent` replaces `SettleSpreadEvent`.
- Indicatives keyed by `kind` (call/put) instead of `position_type`.
- `ManagedWsError::NotSent` / `SendAwaitError::NotSent`; cancels on a locked RFQ end your unselected quotes.
- `bind_rfq` takes mint decimals from a `GetTokens` cache; `PositionSummaryInfo` adds PnL and win/loss stats; its amounts are quote atoms (`Balance`, `realized_pnl: SignedAtoms`), not strings.
- Vaults: structures and collars, `CapitalCycle` in `VaultOperatorConfig`. Breaking: one `VaultTradeTerms { terms: ChainTerms, taker_is_holder, .. }` for every open; `open_position_*` picks the physical or structure instruction; `VaultOpenTerms` gone.
- Breaking: `ChainTerms` fields are private (`position_type()`, `strike()`, `legs_bytes()`, `payer()`); build it with `from_chain`.
- Breaking: `premium_atoms` is `SignedAtoms` (signed atoms, decimal string), not `SignedPrice`.
- Breaking: `SignedPrice::from_f64(value, Rounding)` / `from_decimal(Decimal, Rounding)` round in the given direction; `PriceBounds::clamp`.
- Breaking: `RfqBinding::from_broadcast(rfq, decimals)`; `binding.quote(window, price, valid_until, nonce)`, `sign(maker_owner, signer)`; `QuoteBuildError::Missing` gone.
- Breaking: `QuoteWindow` (from `Venue` / `Welcome`) replaces `min_valid_until`; the window is checked at the clock when signing.
- Breaking: `FeeRates::new` rejects rates above 10 000 bps; `physical_premium` removed (use `Terms::fee`).
- Breaking: `ShapeSet.cash` is `CashShapes::None {}` or `Legs { min_legs, max_legs, max_ratio }` (`CashShapes::legs` checks it); `ShapeSet::new(physical_single, collar, cash)`.
- Breaking: mint scopes are `MintScope::All {}` or `Only { mints }` (`Subscribe`, `SubscriptionUpdated`, `Subscriptions`, `GetMarketsForMaker`); `only` with no mints follows none. `RemoveMints` from `all` is refused with `mint_not_in_scope`.
- Breaking: position `status` filters are `QueryFilter<Vec<PositionStatus>>` (`all` or `only`), not an empty list for all.
- Breaking: `TradeExecuted` and `MyTrades` carry the RFQ's package as the taker traded it: `terms` are the taker's legs and `price` (was `premium`) is positive when the taker paid, for the maker too.
- Breaking: `MarketInfo.pda` → `market_pda` (WS `Markets` and HTTP `/markets`).
- `CapError::MakerBalanceEmpty { mint }` (`maker_balance_empty`): `RfqSkipped` names an empty quote balance instead of `maker_insufficient_balance` with a zero `required`.
- Breaking: failures are typed: `OrderState::Failed.reason` / `OrderExecutionState::Failed.reason` are `OrderFailure { kind, message }`, vault `SwapExecutionState::Failed.reason` is `SwapFailure`; `TradeError::OrderFailed` carries the `OrderFailure`.
- Breaking: `GetOrderStatus` answers `OrderExecutionState::Failed` for a failed order; `confirmed` and `failed` are both final (`OrderState::is_terminal`).
- Breaking: an accumulator quote reports `QuoteState::Distributed { positions, filled, closed }` instead of one `filled`; `QuoteOutcome::Distributed` is final once `closed`.
- Breaking: `MyReferralInfoData.next_slot: InviteSlot` (`available`, `frees_in { seconds }`, `none`) replaces `next_slot_frees_in_seconds`.
- Breaking: `PositionSettlement::Collar` carries `zone` (`CollarZone`); `PendingTerminalOutcome` is `physical { is_otm }` / `not_exercised` (an unfunded ITM buy) / `cash` / `collar` / `liquidated`; vault HTTP `PositionClose::Settled` carries the whole `settlement`.
- Breaking: `PositionState::Liquidated` and vault HTTP `PositionClose::Liquidated` carry `settlement_price` and `received`.
- Breaking: `order_options` is `OrderOptions::Ladder { strikes }` (requested strike first) or `OrderOptions::Exact {}`, not a `Terms` list; `RfqBinding` refuses a ladder on anything but a single physical option.
- Breaking: `MarketDescriptor.chain_id` and the `ChainId` type removed; quotes sign the preimage with Solana's constant chain id 0; `OrderPreimageArgs.chain_id` removed, `build_order_preimage` writes `SOLANA_CHAIN_ID`.
- Breaking: `RfqBroadcast.sent_at_ms` (ms) → `sent_at` (Unix seconds, like `expires_at`).
- Breaking: `GlobalStats.spread_trades_24h` → `structure_trades_24h`, which counts cash structures and collars; `usd` and `total_*` count single physical options only.
- Breaking: `total_premium_quote_atoms` and `Price::after_fee_bps` removed; premiums are `terms::premium_atoms`, fees `Terms::fee`. Quote amounts reject decimals above 18 like the program.
- Breaking: `MarketDecimals` removed: decimals come from `ManagedWsHandle::market_decimals` (the `bind_rfq` token cache); `TokenDecimals` is re-exported from `quote`.
- `/maker` and `/vault` readiness reads the token list, so `bind_rfq` on a ready session does not wait on `GetTokens`.
- Wire evolution: server frames and HTTP responses ignore unknown fields; an unknown frame type is `ServerMessage::Unknown`; an unreadable frame no longer sends `CancelAllQuotes` or reconnects.
- Breaking: `VaultPolicy` and `VaultDelegate` are gone from the contract: `VaultAddresses` drops `policy` and `delegate`, and no vault instruction carries them; `FinalizeVaultCycle` takes 2 accounts.
- Breaking: `VaultManager::set_delegate(delegate, permissions)` (opcode 47) replaces `rotate_delegate` and `disable_delegate`; empty permissions disable the delegate. `VaultAccount.delegate_permissions` reads the delegate's rights from the vault.
- Breaking: `VaultGovernanceUpdate::Policy`, `VaultPolicyUpdate` and HTTP `Vault.policy` / `VaultUpdateKind::Policy` removed.
- Breaking: only recovery swaps take a price section: `VaultSwapKind::Recovery { price_section }` and `RecoveryStage { price_section, main_price_section, .. }`; `VaultSwapPlan.price_section` removed.
- Breaking: `VaultSwapPlan.minimum_out` is `Option<NonZeroU64>`; `None` sets no bound (a stage must still receive something).
- Breaking: `PriceRoute::LEN` is 952 (256-byte reserved tail).
- Breaking: `WsErrorCode::ClockError` removed; the server no longer sends `clock_error`.
- Breaking: caps are plain `used` / `max` (decimal strings, `max` `"0"` = unlimited) with `utilization` on token, market and quote caps; `CapLimit`, `UtilizedLimit` and `QuoteLiabilityPolicy` are gone. `EarnAssetSummary.cap` / `apr` are `Option<EarnCap>` / `Option<AprRange>` structs. `RateLimit` is `{ per_second, burst }` (`0` = unlimited) and `WsRateLimits.liquidity_provider` is `Option<RateLimit>`.
- Breaking: optional values are nullable fields, not tagged unions: `best_price: Option<SignedPrice>` (`Quoted` removed), `IndicativeStrikeBest.price`, `TokenInfo.display: Option<TokenDisplay>`, `GlobalStats.usd: Option<UsdTradeStats>`, `underlying_price: Option<UnderlyingPrice>`, `MarketInfo.settlement_price` (was `settlement`), `MyActiveRfqInfo.locked_order_id` (was `lock`), `RfqState::Closed.winner: Option<RfqWinner>` with `transaction_signature`, swap `Finalized.amounts: Option<SwapAmounts>` / `Failed.transaction_signature`, and `min_expiry_ts` / `max_expiry_ts: Option<SystemTime>` (`TimeBound` removed).
- Breaking: HTTP vault rows: `cap_limit` (`0` = no cap) replaces `capacity`; `active_expiry_ts`, `last_hwm_reset_at`, `deposit_window_set_at`, `balances`, `staging`, `tvl_usd`, `metadata`, stats `generation` (with `started_at`), performance metrics and window returns are nullable; metadata `featured: Option<VaultFeatured>` replaces `listing`. Positions, exposure, cycles and requests carry `Option` values and `transaction_signature`; swap records a plain `transaction_signature`. `Atoms`, `Metric`, `Transaction`, `CountLimit` and the other none/some unions are gone; venue counts are `u64` (`0` = unlimited).
- Breaking: `MintScope::admits` and `ws::reconnect::jittered_reconnect_delay` removed (use `jittered_reconnect_delay_with_ratio(base, 0.2)`); the `chain` feature no longer pulls `solana-keypair`.

## 0.14.0 - 2026-11-29

- Breaking: required `TokenInfo.display` and `VaultMetadata.listing`.
- Breaking: `GetMarketDescriptorsMessage.market_pda` is a `QueryFilter`.

## 0.13.1 - 2026-11-25

- Breaking: `QuoteUpdate { rfq_id, order_id, state }` replaces the eight `Quote*` events and `QuoteCancelled`.
- Breaking: `RfqUpdate` and `OrderUpdate` replace RFQ and order lifecycle events.
- Breaking: `Reply { request_id, result }` answers every command; acks, `RequestError`, swap results gone.
- Breaking: `sell_rfq` → `trade_rfq` with `side`; `Sale*` → `Trade*`, `VaultSaleTerms` → `VaultOpenTerms`.
- Vaults buy from makers: `BUY_FROM_MAKERS`, opcodes 82–85.
- New reject reasons (`rfq_locked`, `quote_locked`, `overloaded`, …); `ServerError::RateLimited`.

## 0.12.0 - 2026-11-16

- Breaking: `chain::vault` and `ChainError::Vault` need the `vault` feature.
- Settle builders move from `chain::vault` to `chain`.
- `solana-sdk` replaced by its component crates; `chain` pulls 106 crates instead of 205.

## 0.11.1 - 2026-11-16

- `withdraw_position_funds` (opcode 81): take a Funded position's deposit back before expiry.

## 0.11.0 - 2026-11-15

- Breaking: atom amounts and `nonce` are JSON decimal strings on WS and HTTP.
- Breaking: times, slots, counts and generations are JSON numbers; `UnixSecondsString` removed.

## 0.10.0 - 2026-11-12

- Breaking: address and time fields renamed by content (`market_pda`, `maker_owner`, `*_at`, …).
- Breaking: HTTP vault routes use tagged unions instead of `null`; typed HTTP fields (`Address32`, …).
- Breaking: `TokenInfo.session` is the current trading status; schedule moved to `TokenInfo.schedule`.
- Breaking: settled physical positions carry `holder`/`writer` amounts; `Welcome.rate_limits` required.
- Races `RfqNotFound`, `QuoteLocked`, `QuoteNotFound`, … are `refresh`; `RfqAlreadyLocked` is `reconcile`.
- `TokenMarketsInfo.session`, `Venue::max_batch_quotes`; managed client reconnects on an unreadable frame.

## 0.9.0 - 2026-11-11

- Breaking: no `null` on the wire for absent facts; tagged unions (`AuthRole`, `QuotedPrice`, `RfqWinner`, …).
- Breaking: `MakerPositionInfo` removed; maker reads return `PositionInfo` with symbols.
- Breaking: indicatives carry `freshness` and a per-strike price union; `UsdTradeStats` removed.

## 0.8.4 - 2026-11-10

- `WelcomeData::rate_limits`: per-connection message budgets.

## 0.8.3 - 2026-11-10

- `ErrorAction` and `ServerError::action()`: what to do after an error.

## 0.8.2 - 2026-11-09

- Breaking: `Venue` drops protocol fee bps; fees are per quote token in `TokenInfo::protocol_fees`.
- `build_maker_withdraw_native_sol_ixs` unwraps only the withdrawn amount.
- `paging::MAX_PAGE_SIZE` (200), `Venue::max_page_size`, `TokenInfo::session`.

## 0.8.1 - 2026-11-09

- `WS_PROTOCOL_VERSION` is `1.0.0` again; 0.8.0 is refused at Hello.

## 0.8.0 - 2026-11-09

- Breaking: indicatives carry a required `side`; buy requests need `TakerBuyRfqs`.
- `PositionInfo.underlying_price`, `RfqLocked` message, `RfqCloseReason::ServerShutdown`.
- Native SOL deposit/withdraw builders for maker custody.
- `io_observer` counts HTTP, WS and RPC traffic; shared HTTP/RPC clients with compression.

## 0.7.3 - 2026-11-05

- Breaking: `RfqCloseReason::LadderTimeout` removed.

## 0.7.2 - 2026-11-04

- Requires the vault-writer program upgrade.
- Breaking: vault builders and delegate bits renamed by role (`open_position_as_writer`, `OPEN_AS_WRITER`, …).
- Breaking: events version 2; `decode_position_event` replaces `decode_spread_event`.
- Vaults write wallet buys: `open_position_for_wallet_holder`, `VaultOpenIntent::Buy`, `SIGN_WRITER_QUOTES`.

## 0.7.1 - 2026-11-03

- `RfqCloseReason::NoEligibleMakers`.

## 0.7.0 - 2026-11-03

- Breaking: `deposit_premium`/`withdraw_premium` → `maker_deposit`/`maker_withdraw` (bytes unchanged).
- Breaking: `PositionInfo` `taker_owner`/`maker_owner` → `writer`/`holder`; `holder_payoff`/`writer_return`.
- Makers quote taker buys via `WsChannel::TakerBuyRfqs`.
- `PositionSettlement::NotExercised`, `PositionState::TerminalPending`.

## 0.6.3

- An undecodable server frame no longer drops the session (`UnreadableFrame`, receiver `Gap`).
- `HttpClient::vault_cycles`, `vault_deposit_requests`, `vault_withdraw_requests`.

## 0.6.2

- Breaking: `MakerDataClient::request` → `request_all`.

## 0.6.1

- Breaking: every WS list takes a required `limit` (≤ 200) and cursor and returns `next_cursor`.
- REST lists take optional `limit` and `cursor`; `MakerDataClient::request_page`, `paging::fetch_all`.

## 0.6.0

- Breaking: WS protocol `1.0.0` with a closed wire; unknown messages and values are rejected.
- Breaking: addresses are `Address32` instead of `String`.
- Breaking: Hello requires `on_disconnect`, `client_name`, `client_version`; feature negotiation removed.
- Breaking: `terms: OptionTerms` + `side` replace `position_type`/`strike`; Subscribe requires `products`.
- Breaking: positions carry `state` and `revision`; queries take `QueryFilter`, `TimeBound` and paging.
- Vaults trade spreads (`VaultSpreadTerms`, opcodes 78–80); `physical_premium`.

## 0.5.7

- `WsErrorCode::InsufficientCollateral`, `TimeOverflow`.

## 0.5.6

- Vault-owner lifecycle builders; own-maker settlement including vault writers.

## 0.5.5

- Breaking: `VaultView.staging` keeps the account slot; `next_step` waits for unstaging.
- Open positions can be funded after market finalization.

## 0.5.4

- Breaking: vault prices come from `PriceRoute` accounts; builders take a price section.
- Breaking: vault swaps are 1–4 hops via the `SwapVenues` registry; `VaultSwapPlan` replaces `VaultSwapRoute`.
- Breaking: staged swaps and second-leg roll (`VaultSwapKind::Staging`, `ensure_current`, `refresh`).
- Breaking: `reqwest` 0.13; `WelcomeData` carries `min_quote_validity_seconds`, `settlement_buffer_seconds`.
- `QuoteOutcomeTracker`, `MakerDataClient::subscribe_messages()`, `decimal` feature.
- `chain-rpc`: `maker_snapshot`, `maker_open_positions`, confirmed sends.

## 0.5.3

- Breaking: `Vault.performance` is a struct; `TrackRecord` removed.
- Breaking: `QuoteFilledMessage` carries `market_pda`, `position_type`, `expiry_ts`.
- `Vault.metadata`, `HttpClient::vault_exposure`, `QuoteBuilder::venue`, `MarketDecimals`.
- `DEVNET_*` / `MAINNET_*` origins; `total_premium_quote_atoms`.

## 0.5.2

- Breaking: `ManagedWsConfig::new` takes the maker owner; `QuoteBuilder` needs `maker_owner`, `min_valid_until`.
- Breaking: quote clients send only in an explicit epoch (`quote_in_epoch`, `replace_in_epoch`, …).
- Breaking: `RfqRequest`, `AcceptQuote`, `SubmitSignedSponsoredTx` require `request_id`.
- Breaking: `Disconnected { close }`; served transactions carry `last_valid_block_height`.
- Breaking: `MarketInfo` adds `expiry_ts`, `is_put`, `is_finalized`; checked account decoders.
- `VaultFleet::discover`, `sell_rfq`, `SendGate`, `build_update_quote_signing_ixs`.

## 0.5.1

- `ReferenceChanged` reaches `/maker/data` sessions.

## 0.5.0

- Breaking: one checked vault signing path (`verify_and_sign_*`); unverified variants removed.
- Breaking: vault opcodes renumbered; `vault-chain` feature removed.
- Breaking: `HttpClient::venue()`, `tokens()`, `markets()`; one `TokenInfo` on WS and HTTP.
- Breaking: payout builders take `DepositPayout` / `WithdrawalPayout`.
- `ReferenceChanged` and `VaultCatalogChanged` pushes; `VaultManager::fund_maker_position`.

## 0.4.3-vaults.1

- `vault` feature: `VaultOperatorClient` on `/vault`.
- `vault-chain` feature: `VaultManager` capital and governance builders, vault decoders.
- `http` feature: read-only `HttpClient` for vaults and markets.
- `SwapQuoteData.direction` replaces `input_mint` / `output_mint`.

## 0.4.3 - 2026-09-18

- Breaking: `QuoteExpiry::to_system_time` returns `Option`; referral counters are `u64`.
- RFQ market PDA and auth challenge are verified before signing.
- Optional `GlobalStats.usd`; decode `Closed` position status.

## 0.4.2 - 2026-09-10

- `managed_quote` sends in its recovered epoch.

## 0.4.1 - 2026-09-10

- Typed indicative responses require Ready and cannot cross a reconnect.

## 0.4.0 - 2026-08-31

- Breaking: required `server_time_unix_ms`, `expires_at`, `sent_at_unix_ms`, chain-event `instruction_index`.
- Breaking: `auto_reconcile` removed; recovery before Ready, commands bound to the connection epoch.
- Breaking: `ManagedWsConfig::new` takes a `SignerLike`; async `ChainClient`; empty default features; MSRV 1.89.
- Breaking: `GetMyQuotes.scope`, `MakerQuoteInfo.state` required; `QuoteRejected.reason` is `CapExceeded`.
- Cancel-on-disconnect by default; `ManagedWsConfig::low_latency()`.
- `MakerQuoteClient`, typed `MakerDataClient` with `GetOrderStatus`, keyset pagination, session resume.

## 0.3.0 - 2026-07-15

- Breaking: WS payloads move to `ws::types`.
- Managed WS: request correlation, bounded queues, gap detection, separate quote and data endpoints.
- Async Ed25519 signing, native SOL funding, referral types.

## 0.2.0

- Breaking: `get_maker_balances` → `get_mm_summary` / `MmSummaryData`.
- `PositionUpdated.caps_snapshot`, `AuthSuccessData.maker_pda`; rows carry mint, symbol, decimals.

## 0.1.0

- Initial release: `WsClient`, reconnecting `ManagedWs`, order signing, chain instruction builders.
