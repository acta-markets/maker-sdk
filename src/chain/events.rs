use super::ChainError;
use crate::terms::ChainTerms;

/// The one event every open emits, whoever writes and holds.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PositionOpenedEvent {
    pub position_pda: [u8; 32],
    pub market_pda: [u8; 32],
    pub order_id: [u8; 32],
    pub writer: [u8; 32],
    pub holder: [u8; 32],
    /// `Position.flags`: bit 0 a vault writes, bit 1 a vault holds, bit 2 the taker bought,
    /// bit 3 a standing order writes (`ORDER_WRITER`).
    pub flags: u8,
    pub taker_is_holder: bool,
    /// The holder's terms.
    pub terms: ChainTerms,
    pub quantity: u64,
    pub price: u64,
    pub gross_premium: u64,
    pub net_premium: u64,
    pub protocol_fee: u64,
    /// The writer's collateral, then the holder's (cash structures and collars).
    pub collateral: u64,
    pub holder_collateral: u64,
    pub valid_until: u64,
    pub created_at: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SettleStructureEvent {
    pub settler: [u8; 32],
    pub writer: [u8; 32],
    pub holder: [u8; 32],
    pub position_pda: [u8; 32],
    pub market_pda: [u8; 32],
    pub final_status: u8,
    pub is_otm: bool,
    pub holder_payoff: u64,
    pub writer_return: u64,
}

/// The position events this module decodes; other kinds are skipped.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum PositionEvent {
    Opened(PositionOpenedEvent),
    StructureSettled(SettleStructureEvent),
}

const HEADER: &[u8; 5] = b"ACTA\x03";
const POSITION_OPENED: u8 = 11;
const SETTLE_STRUCTURE: u8 = 79;
const FLAG_TAKER_BUY: u8 = 1 << 2;

/// Decode an ACTA version-3 envelope. Other event kinds return None.
pub fn decode_position_event(data: &[u8]) -> Result<Option<PositionEvent>, ChainError> {
    if data.len() < 6 || &data[..5] != HEADER {
        return Err(ChainError::InvalidAccountData);
    }
    let bytes = &data[6..];
    let array = |offset: usize| -> Result<[u8; 32], ChainError> {
        bytes
            .get(offset..offset + 32)
            .and_then(|s| s.try_into().ok())
            .ok_or(ChainError::InvalidAccountData)
    };
    let word = |offset: usize| -> Result<u64, ChainError> {
        let value = bytes
            .get(offset..offset + 8)
            .and_then(|s| s.try_into().ok())
            .ok_or(ChainError::InvalidAccountData)?;
        Ok(u64::from_le_bytes(value))
    };
    Ok(Some(match data[5] {
        POSITION_OPENED => {
            if bytes.len() != 284 {
                return Err(ChainError::InvalidAccountData);
            }
            let flags = bytes[160];
            let legs = bytes[170..211]
                .try_into()
                .map_err(|_| ChainError::InvalidAccountData)?;
            let terms = ChainTerms::from_chain(bytes[161], word(162)?, legs, bytes[211])
                .map_err(|_| ChainError::InvalidPositionType(bytes[161]))?;
            PositionEvent::Opened(PositionOpenedEvent {
                position_pda: array(0)?,
                market_pda: array(32)?,
                order_id: array(64)?,
                writer: array(96)?,
                holder: array(128)?,
                flags,
                taker_is_holder: flags & FLAG_TAKER_BUY != 0,
                terms,
                quantity: word(212)?,
                price: word(220)?,
                gross_premium: word(228)?,
                net_premium: word(236)?,
                protocol_fee: word(244)?,
                collateral: word(252)?,
                holder_collateral: word(260)?,
                valid_until: word(268)?,
                created_at: word(276)?,
            })
        }
        SETTLE_STRUCTURE => {
            if bytes.len() != 178 || bytes[160] != 4 || bytes[161] > 1 {
                return Err(ChainError::InvalidAccountData);
            }
            PositionEvent::StructureSettled(SettleStructureEvent {
                settler: array(0)?,
                writer: array(32)?,
                holder: array(64)?,
                position_pda: array(96)?,
                market_pda: array(128)?,
                final_status: bytes[160],
                is_otm: bytes[161] == 1,
                holder_payoff: word(162)?,
                writer_return: word(170)?,
            })
        }
        _ => return Ok(None),
    }))
}
