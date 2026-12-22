//! Packages in legs, the one vocabulary of RFQs, quotes, positions and trades.
//!
//! [`Terms`] is what one party gets: the taker's package in an RFQ, the viewer's side of a
//! position. A quote is one [`SignedPrice`] per package unit: positive, the taker pays.
//! [`Terms::open`] maps a package and price onto what the program stores ([`ChainTerms`]).

use serde::{Deserialize, Serialize};

use crate::types::ids::{Quantity, Strike};
use crate::types::{Decimals, PRICE_SCALE};

pub const MAX_LEGS: usize = 4;
pub const RATIO_MAX: u8 = 4;
pub const LEG_BYTES: usize = 10;
pub const LEGS_BYTES: usize = 1 + MAX_LEGS * LEG_BYTES;

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum TermsError {
    #[error("a package has 1 to {MAX_LEGS} legs")]
    LegCount,
    #[error(
        "legs need a positive strike, a ratio in ±1..=±{RATIO_MAX}, and one leg per strike and kind"
    )]
    InvalidLeg,
    #[error(
        "cash legs must have bounded losses (call ratios sum to zero) and a payoff that is not constant"
    )]
    Unbounded,
    #[error(
        "physical terms are one leg with ratio ±1, or a put below a call with opposite ratios ±1"
    )]
    Physical,
    #[error("a single option's price is nonzero and signed by its side")]
    PriceSign,
    #[error("the premium payer cannot gain more than it pays")]
    Premium,
    #[error("amount overflow")]
    Overflow,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum LegKind {
    Call = 0,
    Put = 1,
}

/// One option leg; `ratio` is signed from the party's side: positive, it is long the leg.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct Leg {
    pub kind: LegKind,
    pub strike: Strike,
    pub ratio: i8,
}

impl Leg {
    #[must_use]
    pub const fn new(kind: LegKind, strike: u64, ratio: i8) -> Self {
        Self {
            kind,
            strike: Strike::new(strike),
            ratio,
        }
    }

    fn intrinsic(self, price: u64) -> u64 {
        match self.kind {
            LegKind::Call => price.saturating_sub(self.strike.value()),
            LegKind::Put => self.strike.value().saturating_sub(price),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Settlement {
    Cash,
    Physical,
}

/// Per package unit, at `PRICE_SCALE` like strikes, from the taker's side: positive, the taker
/// pays. A canonical decimal string on the wire.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct SignedPrice(pub i64);

/// The signed prices the program opens a package at, both ends inclusive.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct PriceBounds {
    pub min: i64,
    pub max: i64,
}

impl PriceBounds {
    #[must_use]
    pub const fn contains(self, price: SignedPrice) -> bool {
        self.min <= price.0 && price.0 <= self.max
    }

    /// The nearest price inside the bounds.
    #[must_use]
    pub fn clamp(self, price: SignedPrice) -> SignedPrice {
        SignedPrice(price.0.min(self.max).max(self.min))
    }
}

/// Which way a price off the `PRICE_SCALE` grid goes.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Rounding {
    /// Toward negative infinity: the taker pays less.
    Floor,
    /// Toward positive infinity: the taker pays more.
    Ceil,
}

impl SignedPrice {
    /// From the exact binary value of a price in quote tokens per underlying token. `None` when
    /// not finite or beyond `i64`. For decimal literals use `from_decimal` (feature `decimal`).
    #[must_use]
    pub fn from_f64(value: f64, rounding: Rounding) -> Option<Self> {
        if !value.is_finite() {
            return None;
        }
        let bits = value.to_bits();
        let exponent = i32::try_from((bits >> 52) & 0x7ff).ok()?;
        let fraction = bits & ((1 << 52) - 1);
        let (mantissa, shift) = if exponent == 0 {
            (fraction, 1074)
        } else {
            (fraction | 1 << 52, 1075 - exponent)
        };
        // |value| ≥ 2^52 is past i64 once scaled; a shift past 100 leaves only the sign.
        let shift = u32::try_from(shift).ok().filter(|&s| s > 0)?.min(100);
        let scaled = i128::from(mantissa) * i128::from(PRICE_SCALE);
        let scaled = if bits >> 63 == 1 { -scaled } else { scaled };
        let units = match rounding {
            Rounding::Floor => scaled >> shift,
            Rounding::Ceil => -((-scaled) >> shift),
        };
        i64::try_from(units).ok().map(Self)
    }
}

impl Serialize for SignedPrice {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&self.0)
    }
}

impl<'de> Deserialize<'de> for SignedPrice {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        crate::wire::deserialize_decimal_i64(deserializer).map(Self)
    }
}

/// The packages a maker quotes or a market trades: single physical options, collars, and cash
/// packages.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct ShapeSet {
    physical_single: bool,
    collar: bool,
    cash: CashShapes,
}

/// Cash packages of `min_legs..=max_legs` legs, each `|ratio| <= max_ratio`, or none.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum CashShapes {
    None {},
    Legs(CashLegs),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(try_from = "RawCashLegs")]
pub struct CashLegs {
    min_legs: u8,
    max_legs: u8,
    max_ratio: u8,
}

#[derive(Deserialize)]
struct RawCashLegs {
    min_legs: u8,
    max_legs: u8,
    max_ratio: u8,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
#[error(
    "cash shapes need 1 <= min_legs <= max_legs <= {MAX_LEGS} and 1 <= max_ratio <= {RATIO_MAX}"
)]
pub struct InvalidShapeSet;

impl TryFrom<RawCashLegs> for CashLegs {
    type Error = InvalidShapeSet;
    fn try_from(raw: RawCashLegs) -> Result<Self, InvalidShapeSet> {
        match CashShapes::legs(raw.min_legs, raw.max_legs, raw.max_ratio)? {
            CashShapes::Legs(legs) => Ok(legs),
            CashShapes::None {} => Err(InvalidShapeSet),
        }
    }
}

impl CashShapes {
    /// # Errors
    /// Unless `1 <= min_legs <= max_legs <= MAX_LEGS` and `1 <= max_ratio <= RATIO_MAX`.
    pub const fn legs(min_legs: u8, max_legs: u8, max_ratio: u8) -> Result<Self, InvalidShapeSet> {
        if 1 <= min_legs
            && min_legs <= max_legs
            && max_legs as usize <= MAX_LEGS
            && 1 <= max_ratio
            && max_ratio <= RATIO_MAX
        {
            Ok(Self::Legs(CashLegs {
                min_legs,
                max_legs,
                max_ratio,
            }))
        } else {
            Err(InvalidShapeSet)
        }
    }
}

impl CashLegs {
    #[must_use]
    pub const fn min_legs(self) -> u8 {
        self.min_legs
    }

    #[must_use]
    pub const fn max_legs(self) -> u8 {
        self.max_legs
    }

    #[must_use]
    pub const fn max_ratio(self) -> u8 {
        self.max_ratio
    }
}

impl ShapeSet {
    pub const ALL: Self = Self::new(
        true,
        true,
        CashShapes::Legs(CashLegs {
            min_legs: 1,
            max_legs: MAX_LEGS as u8,
            max_ratio: RATIO_MAX,
        }),
    );
    pub const PHYSICAL: Self = Self::new(true, false, CashShapes::None {});
    pub const NONE: Self = Self::new(false, false, CashShapes::None {});

    #[must_use]
    pub const fn new(physical_single: bool, collar: bool, cash: CashShapes) -> Self {
        Self {
            physical_single,
            collar,
            cash,
        }
    }

    #[must_use]
    pub const fn physical_single(self) -> bool {
        self.physical_single
    }

    #[must_use]
    pub const fn collar(self) -> bool {
        self.collar
    }

    #[must_use]
    pub const fn cash(self) -> CashShapes {
        self.cash
    }

    #[must_use]
    pub fn admits(self, terms: &Terms) -> bool {
        match terms.settlement() {
            Settlement::Cash => match self.cash {
                CashShapes::None {} => false,
                CashShapes::Legs(bounds) => {
                    (usize::from(bounds.min_legs)..=usize::from(bounds.max_legs))
                        .contains(&terms.legs().len())
                        && terms
                            .legs()
                            .iter()
                            .all(|leg| leg.ratio.unsigned_abs() <= bounds.max_ratio)
                }
            },
            Settlement::Physical if terms.legs().len() == 1 => self.physical_single,
            Settlement::Physical => self.collar,
        }
    }
}

/// Who pays the premium on chain.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Payer {
    Holder = 0,
    Writer = 1,
}

/// Quantity and decimals that turn per-unit amounts into atoms.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Scale {
    pub quantity: Quantity,
    pub quote_decimals: Decimals,
    pub underlying_decimals: Decimals,
}

/// Atoms one side locks at open, in the mint it locks them in.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Lock {
    Quote(u64),
    Underlying(u64),
}

/// A quote token's protocol fee rates, from `TokenInfo.protocol_fees`; each at most 10 000 bps.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct FeeRates {
    premium_bps: u16,
    volume_bps: u16,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
#[error("a fee rate is above 10 000 bps")]
pub struct InvalidFeeRates;

impl FeeRates {
    /// # Errors
    /// A rate above 10 000 bps.
    pub const fn new(premium_bps: u16, volume_bps: u16) -> Result<Self, InvalidFeeRates> {
        if premium_bps > 10_000 || volume_bps > 10_000 {
            return Err(InvalidFeeRates);
        }
        Ok(Self {
            premium_bps,
            volume_bps,
        })
    }

    #[must_use]
    pub const fn premium_bps(self) -> u16 {
        self.premium_bps
    }

    #[must_use]
    pub const fn volume_bps(self) -> u16 {
        self.volume_bps
    }
}

/// A fill's premium in quote atoms: the gross, the protocol fee, what the receiver nets, and
/// what the payer sends (`net + fee`: when a structure's fee exceeds the premium, the payer
/// covers the rest).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Fee {
    pub gross_premium: u64,
    pub protocol_fee: u64,
    pub net_premium: u64,
    pub payer_premium: u64,
}

/// One party's package: canonical legs (sorted by strike, then kind) and the settlement.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(try_from = "TermsWire", into = "TermsWire")]
pub struct Terms {
    settlement: Settlement,
    len: u8,
    legs: [Leg; MAX_LEGS],
}

#[derive(Serialize, Deserialize)]
struct TermsWire {
    settlement: Settlement,
    legs: Vec<Leg>,
}

impl TryFrom<TermsWire> for Terms {
    type Error = TermsError;
    fn try_from(wire: TermsWire) -> Result<Self, TermsError> {
        Self::new(wire.settlement, &wire.legs)
    }
}

impl From<Terms> for TermsWire {
    fn from(terms: Terms) -> Self {
        Self {
            settlement: terms.settlement,
            legs: terms.legs().to_vec(),
        }
    }
}

const NO_LEG: Leg = Leg::new(LegKind::Call, 0, 0);

impl Terms {
    /// Sorts the legs and checks the program's rules: cash legs are bounded and not constant;
    /// physical terms are one ±1 option or a collar (put below call, opposite ±1 ratios).
    ///
    /// # Errors
    /// See [`TermsError`].
    pub fn new(settlement: Settlement, input: &[Leg]) -> Result<Self, TermsError> {
        if input.is_empty() || input.len() > MAX_LEGS {
            return Err(TermsError::LegCount);
        }
        let mut legs = [NO_LEG; MAX_LEGS];
        legs[..input.len()].copy_from_slice(input);
        legs[..input.len()].sort_unstable_by_key(|leg| (leg.strike, leg.kind));
        #[allow(clippy::cast_possible_truncation)]
        let terms = Self {
            settlement,
            len: input.len() as u8,
            legs,
        };
        let legs = terms.legs();
        if legs.iter().any(|leg| {
            leg.strike.value() == 0 || leg.ratio == 0 || leg.ratio.unsigned_abs() > RATIO_MAX
        }) || legs
            .windows(2)
            .any(|pair| (pair[0].strike, pair[0].kind) == (pair[1].strike, pair[1].kind))
        {
            return Err(TermsError::InvalidLeg);
        }
        match (settlement, legs) {
            (Settlement::Cash, _) => {
                let call_slope: i32 = legs
                    .iter()
                    .filter(|leg| leg.kind == LegKind::Call)
                    .map(|leg| i32::from(leg.ratio))
                    .sum();
                let at_zero = terms.payoff(0);
                if call_slope != 0
                    || legs
                        .iter()
                        .all(|leg| terms.payoff(leg.strike.value()) == at_zero)
                {
                    return Err(TermsError::Unbounded);
                }
            }
            (Settlement::Physical, [one]) if one.ratio.abs() == 1 => {}
            (Settlement::Physical, [put, call])
                if put.kind == LegKind::Put
                    && call.kind == LegKind::Call
                    && put.strike < call.strike
                    && put.ratio.abs() == 1
                    && call.ratio == -put.ratio => {}
            (Settlement::Physical, _) => return Err(TermsError::Physical),
        }
        Ok(terms)
    }

    /// # Errors
    /// See [`Self::new`].
    pub fn cash(legs: &[Leg]) -> Result<Self, TermsError> {
        Self::new(Settlement::Cash, legs)
    }

    /// # Errors
    /// See [`Self::new`].
    pub fn physical(legs: &[Leg]) -> Result<Self, TermsError> {
        Self::new(Settlement::Physical, legs)
    }

    #[must_use]
    pub fn legs(&self) -> &[Leg] {
        &self.legs[..usize::from(self.len)]
    }

    #[must_use]
    pub const fn settlement(&self) -> Settlement {
        self.settlement
    }

    /// The single physical leg, for a covered call, cash-secured put or bought option.
    #[must_use]
    pub fn physical_single(&self) -> Option<Leg> {
        match (self.settlement, self.legs()) {
            (Settlement::Physical, [one]) => Some(*one),
            _ => None,
        }
    }

    #[must_use]
    pub fn is_collar(&self) -> bool {
        self.settlement == Settlement::Physical && self.len == 2
    }

    /// The other party's package: every ratio negated.
    #[must_use]
    pub fn negate(&self) -> Self {
        let mut out = *self;
        for leg in &mut out.legs[..usize::from(self.len)] {
            leg.ratio = -leg.ratio;
        }
        out
    }

    /// Σ ratio × `price(leg)`: the package's value from per-leg marks, in the marks' unit.
    pub fn value(&self, mut price: impl FnMut(&Leg) -> f64) -> f64 {
        self.legs()
            .iter()
            .map(|leg| f64::from(leg.ratio) * price(leg))
            .sum()
    }

    /// Whether the taker of this package holds on chain, when no price can change it: a physical
    /// option or collar by its legs, a cash package when one side cannot lose. `None`: the sign
    /// of the price decides.
    #[must_use]
    pub fn taker_holds(&self) -> Option<bool> {
        match (self.settlement, self.legs()) {
            (Settlement::Physical, [one]) => Some(one.ratio > 0),
            (Settlement::Physical, legs) => Some(legs[0].ratio < 0),
            (Settlement::Cash, _) => match self.worst_and_best() {
                (0, _) => Some(true),
                (_, 0) => Some(false),
                _ => None,
            },
        }
    }

    /// This side's payoff per unit at `price`, at `PRICE_SCALE`.
    #[must_use]
    pub fn payoff(&self, price: u64) -> i128 {
        self.legs()
            .iter()
            .map(|leg| i128::from(leg.ratio) * i128::from(leg.intrinsic(price)))
            .sum()
    }

    /// The most this side can lose and gain per unit; the extremes of a cash payoff lie at zero
    /// or at a strike.
    fn worst_and_best(&self) -> (u128, u128) {
        let (min, max) =
            self.legs()
                .iter()
                .fold((self.payoff(0), self.payoff(0)), |(min, max), leg| {
                    let value = self.payoff(leg.strike.value());
                    (min.min(value), max.max(value))
                });
        (min.min(0).unsigned_abs(), max.max(0).unsigned_abs())
    }

    /// What this side locks at open, whatever the price: a cash package's worst case in quote,
    /// a written option's collateral, a collar writer's underlying or holder's put notional.
    ///
    /// # Errors
    /// Overflow beyond `u64`.
    pub fn collateral(&self, scale: Scale) -> Result<Lock, TermsError> {
        if self.settlement == Settlement::Cash {
            return quote_atoms(self.worst_and_best().0, scale, true).map(Lock::Quote);
        }
        let first = self.legs[0];
        Ok(match (self.is_collar(), first.kind, first.ratio > 0) {
            (false, _, true) => Lock::Quote(0),
            (false, LegKind::Call, false) | (true, _, true) => {
                Lock::Underlying(scale.quantity.value())
            }
            (_, _, false) => {
                Lock::Quote(quote_atoms(u128::from(first.strike.value()), scale, false)?)
            }
        })
    }

    /// What the maker of an RFQ for this package locks: the other side's collateral.
    ///
    /// # Errors
    /// Overflow beyond `u64`.
    pub fn maker_collateral(&self, scale: Scale) -> Result<Lock, TermsError> {
        self.negate().collateral(scale)
    }

    /// What the program charges and transfers for a fill at `price`: the premium fee capped by
    /// the volume fee on the strike for a single option; the volume fee on the quote notional
    /// (both sides' cash lock, or a collar's call notional) otherwise.
    ///
    /// # Errors
    /// [`TermsError::Overflow`] past `u64`.
    pub fn fee(
        &self,
        price: SignedPrice,
        scale: Scale,
        rates: FeeRates,
    ) -> Result<Fee, TermsError> {
        let price = u128::from(price.0.unsigned_abs());
        let bps = |amount: u128, bps: u16| (amount * u128::from(bps)).div_ceil(10_000);
        let gross = quote_atoms(price, scale, false)?;
        let notional = match (self.settlement, self.legs()) {
            (Settlement::Cash, _) => {
                let (worst, best) = self.worst_and_best();
                quote_atoms(worst, scale, true)?
                    .checked_add(quote_atoms(best, scale, true)?)
                    .ok_or(TermsError::Overflow)?
            }
            (Settlement::Physical, [one]) => {
                quote_atoms(u128::from(one.strike.value()), scale, false)?
            }
            (Settlement::Physical, legs) => {
                quote_atoms(u128::from(legs[1].strike.value()), scale, false)?
            }
        };
        let volume_fee = u64::try_from(bps(u128::from(notional), rates.volume_bps))
            .map_err(|_| TermsError::Overflow)?;
        let protocol_fee = if self.physical_single().is_some() {
            let premium_fee = u64::try_from(bps(u128::from(gross), rates.premium_bps))
                .map_err(|_| TermsError::Overflow)?;
            premium_fee.min(volume_fee)
        } else {
            volume_fee
        };
        Ok(Fee {
            gross_premium: gross,
            protocol_fee,
            net_premium: gross.saturating_sub(protocol_fee),
            payer_premium: gross.max(protocol_fee),
        })
    }

    /// The taker's package at a signed price, as the program opens it.
    ///
    /// Cash: the paying side holds and pays; at zero the side that can gain holds. A single
    /// physical option: a long taker pays, a short taker is paid. A collar: the legs fix the
    /// roles and either side may pay.
    ///
    /// # Errors
    /// [`TermsError::PriceSign`] on a zero or wrong-signed single option price,
    /// [`TermsError::Premium`] when the payer cannot gain more than it pays.
    pub fn open(&self, price: SignedPrice) -> Result<Open, TermsError> {
        let atoms = price.0.unsigned_abs();
        let (chain, taker_is_holder) = match (self.settlement, self.legs()) {
            (Settlement::Cash, _) => {
                let holds = price.0 > 0 || (price.0 == 0 && self.worst_and_best().1 > 0);
                let legs = if holds { *self } else { self.negate() };
                if u128::from(atoms) >= legs.worst_and_best().1 {
                    return Err(TermsError::Premium);
                }
                (ChainTerms::structure(&legs, Payer::Holder), holds)
            }
            (Settlement::Physical, [one]) => {
                let long = one.ratio > 0;
                if price.0 == 0 || (price.0 > 0) != long {
                    return Err(TermsError::PriceSign);
                }
                (
                    ChainTerms::physical(one.kind == LegKind::Put, one.strike.value()),
                    long,
                )
            }
            (Settlement::Physical, legs) => {
                let holds = legs[0].ratio < 0;
                let payer = if (price.0 < 0) == holds {
                    Payer::Writer
                } else {
                    Payer::Holder
                };
                if payer == Payer::Writer && atoms >= legs[0].strike.value() {
                    return Err(TermsError::Premium);
                }
                let holder = if holds { *self } else { self.negate() };
                let mut chain = ChainTerms::structure(&holder, payer);
                chain.position_type = PositionType::Collar;
                (chain, holds)
            }
        };
        Ok(Open {
            chain,
            taker_is_holder,
            price: atoms,
        })
    }

    /// The prices [`Terms::open`] accepts, both ends inclusive, so a quote can be checked before
    /// it is sent: a physical option's sign; a cash package's payer paying less than it can gain;
    /// a collar writer paying less than the put strike.
    #[must_use]
    pub fn price_bounds(&self) -> PriceBounds {
        #[allow(clippy::cast_possible_truncation, clippy::cast_possible_wrap)]
        let below = |limit: u128| {
            let last = limit.saturating_sub(1);
            if last > i64::MAX as u128 {
                i64::MAX
            } else {
                last as i64
            }
        };
        match (self.settlement, self.legs()) {
            (Settlement::Cash, _) => {
                let (worst, best) = self.worst_and_best();
                PriceBounds {
                    min: -below(worst),
                    max: below(best),
                }
            }
            (Settlement::Physical, [one]) if one.ratio > 0 => PriceBounds {
                min: 1,
                max: i64::MAX,
            },
            (Settlement::Physical, [_]) => PriceBounds {
                min: i64::MIN,
                max: -1,
            },
            (Settlement::Physical, legs) => {
                let put_strike = legs[0].strike.value();
                if legs[0].ratio < 0 {
                    PriceBounds {
                        min: -below(u128::from(put_strike)),
                        max: i64::MAX,
                    }
                } else {
                    PriceBounds {
                        min: i64::MIN,
                        max: below(u128::from(put_strike)),
                    }
                }
            }
        }
    }

    /// The legs in the program's layout: count, then strike, kind and ratio per leg.
    #[must_use]
    pub fn encode(&self) -> [u8; LEGS_BYTES] {
        let mut out = [0; LEGS_BYTES];
        out[0] = self.len;
        for (leg, at) in self.legs().iter().zip((1..).step_by(LEG_BYTES)) {
            out[at..at + 8].copy_from_slice(&leg.strike.value().to_le_bytes());
            out[at + 8] = leg.kind as u8;
            out[at + 9] = leg.ratio.to_le_bytes()[0];
        }
        out
    }

    fn decode(settlement: Settlement, bytes: &[u8; LEGS_BYTES]) -> Result<Self, TermsError> {
        let count = usize::from(bytes[0]).min(MAX_LEGS);
        let mut legs = [NO_LEG; MAX_LEGS];
        for (index, slot) in legs[..count].iter_mut().enumerate() {
            let at = 1 + index * LEG_BYTES;
            let mut strike = [0; 8];
            strike.copy_from_slice(&bytes[at..at + 8]);
            let kind = match bytes[at + 8] {
                0 => LegKind::Call,
                1 => LegKind::Put,
                _ => return Err(TermsError::InvalidLeg),
            };
            *slot = Leg::new(
                kind,
                u64::from_le_bytes(strike),
                i8::from_le_bytes([bytes[at + 9]]),
            );
        }
        let terms = Self::new(settlement, &legs[..count])?;
        if terms.encode() == *bytes {
            Ok(terms)
        } else {
            Err(TermsError::InvalidLeg)
        }
    }
}

/// What a quoted RFQ opens on chain.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Open {
    pub chain: ChainTerms,
    pub taker_is_holder: bool,
    /// The chain premium per unit, at `PRICE_SCALE`.
    pub price: u64,
}

/// The program's position type byte, named as in the program.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
#[repr(u8)]
pub enum PositionType {
    /// A physical call; the writer locks underlying.
    CoveredCall = 0,
    /// A physical put; the writer locks the strike in quote. Not a cash-settled put: those are
    /// [`Self::Structure`].
    CashSecuredPut = 1,
    /// Cash-settled legs; both sides lock quote.
    Structure = 2,
    /// A physical put below a call.
    Collar = 3,
}

impl PositionType {
    /// A cash structure or a collar: legs, not one strike.
    #[must_use]
    pub const fn has_legs(self) -> bool {
        matches!(self, Self::Structure | Self::Collar)
    }
}

impl TryFrom<u8> for PositionType {
    type Error = InvalidChainTerms;

    fn try_from(byte: u8) -> Result<Self, Self::Error> {
        Ok(match byte {
            0 => Self::CoveredCall,
            1 => Self::CashSecuredPut,
            2 => Self::Structure,
            3 => Self::Collar,
            _ => return Err(InvalidChainTerms),
        })
    }
}

/// A position's terms as the program stores them, from the holder's side: the position type,
/// the physical strike, the legs bytes and the premium payer. Built only by the checked
/// constructors:
///
/// ```compile_fail
/// use acta_maker_sdk::terms::{ChainTerms, Payer, PositionType};
/// let _ = ChainTerms {
///     position_type: PositionType::Structure,
///     strike: 1,
///     legs: [0; acta_maker_sdk::terms::LEGS_BYTES],
///     payer: Payer::Holder,
/// };
/// ```
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct ChainTerms {
    position_type: PositionType,
    strike: u64,
    legs: [u8; LEGS_BYTES],
    payer: Payer,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
#[error("invalid position terms")]
pub struct InvalidChainTerms;

impl ChainTerms {
    #[must_use]
    pub const fn position_type(&self) -> PositionType {
        self.position_type
    }

    /// The physical strike; zero for legs.
    #[must_use]
    pub const fn strike(&self) -> u64 {
        self.strike
    }

    /// The holder's legs in the program's layout; zeroed for a physical option.
    #[must_use]
    pub const fn legs_bytes(&self) -> &[u8; LEGS_BYTES] {
        &self.legs
    }

    #[must_use]
    pub const fn payer(&self) -> Payer {
        self.payer
    }

    /// A closed position's zeroed tombstone, whose terms the program no longer checks.
    #[cfg(feature = "chain")]
    pub(crate) const fn unchecked(
        position_type: PositionType,
        strike: u64,
        legs: [u8; LEGS_BYTES],
    ) -> Self {
        Self {
            position_type,
            strike,
            legs,
            payer: Payer::Holder,
        }
    }

    /// A covered call or, with `is_put`, a cash-secured put.
    #[must_use]
    pub const fn physical(is_put: bool, strike: u64) -> Self {
        Self {
            position_type: if is_put {
                PositionType::CashSecuredPut
            } else {
                PositionType::CoveredCall
            },
            strike,
            legs: [0; LEGS_BYTES],
            payer: Payer::Holder,
        }
    }

    /// A cash structure of the holder's legs.
    ///
    /// # Errors
    /// Legs that are not a cash package.
    pub fn cash(holder: &Terms, payer: Payer) -> Result<Self, TermsError> {
        if holder.settlement() != Settlement::Cash {
            return Err(TermsError::Physical);
        }
        Ok(Self::structure(holder, payer))
    }

    /// The program's premium rule at open: the payer of a structure gains more than it pays;
    /// a collar writer pays less than the put strike.
    #[must_use]
    pub fn admits(&self, price: u64) -> bool {
        let Ok(holder) = self.side(true) else {
            return false;
        };
        let (holder_loss, holder_gain) = holder.worst_and_best();
        match (self.position_type, self.payer) {
            (PositionType::Structure, Payer::Holder) => u128::from(price) < holder_gain,
            (PositionType::Structure, Payer::Writer) => u128::from(price) < holder_loss,
            (PositionType::Collar, Payer::Writer) => price < holder.legs[0].strike.value(),
            _ => true,
        }
    }

    fn structure(holder: &Terms, payer: Payer) -> Self {
        Self {
            position_type: PositionType::Structure,
            strike: 0,
            legs: holder.encode(),
            payer,
        }
    }

    /// From the `Position` account or `PositionOpened`.
    ///
    /// # Errors
    /// An unknown type, a strike or legs on the wrong type, or non-canonical legs.
    pub fn from_chain(
        position_type: u8,
        strike: u64,
        legs: [u8; LEGS_BYTES],
        payer: u8,
    ) -> Result<Self, InvalidChainTerms> {
        let payer = match payer {
            0 => Payer::Holder,
            1 => Payer::Writer,
            _ => return Err(InvalidChainTerms),
        };
        let terms = Self {
            position_type: PositionType::try_from(position_type)?,
            strike,
            legs,
            payer,
        };
        terms.side(true)?;
        Ok(terms)
    }

    /// The legs one side holds: the holder's as stored, the writer's negated.
    ///
    /// # Errors
    /// Fields that are not one of the four shapes.
    pub fn side(&self, holder: bool) -> Result<Terms, InvalidChainTerms> {
        let physical = self.legs == [0; LEGS_BYTES] && self.payer == Payer::Holder;
        let terms = match (self.position_type, self.strike) {
            (PositionType::CoveredCall, strike) if physical => {
                Terms::physical(&[Leg::new(LegKind::Call, strike, 1)])
            }
            (PositionType::CashSecuredPut, strike) if physical => {
                Terms::physical(&[Leg::new(LegKind::Put, strike, 1)])
            }
            (PositionType::Structure, 0) => Terms::decode(Settlement::Cash, &self.legs),
            (PositionType::Collar, 0) => Terms::decode(Settlement::Physical, &self.legs)
                .ok()
                .filter(|terms| terms.is_collar() && terms.legs[0].ratio < 0)
                .ok_or(TermsError::Physical),
            _ => Err(TermsError::Physical),
        }
        .map_err(|_| InvalidChainTerms)?;
        Ok(if holder { terms } else { terms.negate() })
    }
}

/// The premium a quote moves for `scale.quantity` at `price` per unit, in quote atoms, as the
/// program rounds it.
///
/// # Errors
/// [`TermsError::Overflow`] past `u64`.
pub fn premium_atoms(price: u64, scale: Scale) -> Result<u64, TermsError> {
    quote_atoms(u128::from(price), scale, false)
}

/// `per_unit × quantity` in quote atoms, as the program rounds it.
pub(crate) fn quote_atoms(per_unit: u128, scale: Scale, round_up: bool) -> Result<u64, TermsError> {
    let pow10 = |d: Decimals| match d.value() {
        decimals @ 0..=18 => Ok(10u128.pow(u32::from(decimals))),
        _ => Err(TermsError::Overflow),
    };
    let quote = pow10(scale.quote_decimals)?;
    let denom = u128::from(PRICE_SCALE)
        .checked_mul(pow10(scale.underlying_decimals)?)
        .ok_or(TermsError::Overflow)?;
    let num = per_unit
        .checked_mul(u128::from(scale.quantity.value()))
        .ok_or(TermsError::Overflow)?;
    let atoms = if quote <= denom {
        let divisor = denom / quote;
        num / divisor + u128::from(round_up && num % divisor != 0)
    } else {
        num.checked_mul(quote / denom).ok_or(TermsError::Overflow)?
    };
    u64::try_from(atoms).map_err(|_| TermsError::Overflow)
}

/// A covered call the taker writes, for tests.
#[cfg(all(test, feature = "ws-client"))]
pub(crate) fn written_call(strike: u64) -> Terms {
    Terms::physical(&[Leg::new(LegKind::Call, strike, -1)]).unwrap()
}

#[cfg(test)]
#[path = "terms_tests.rs"]
mod tests;
