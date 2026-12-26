"""Instructions that move a maker's or a vault's funds."""

from __future__ import annotations

from solders.instruction import AccountMeta, Instruction
from solders.pubkey import Pubkey

from .orders import ACTA_PROGRAM_ID
from .terms import U64_MAX, PositionType

ASSOCIATED_TOKEN_PROGRAM = Pubkey.from_string("ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL")
SYSTEM_PROGRAM = Pubkey.from_string("11111111111111111111111111111111")
RENT_SYSVAR = Pubkey.from_string("SysvarRent111111111111111111111111111111111")
TOKEN_PROGRAM = Pubkey.from_string("TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA")
TOKEN_2022_PROGRAM = Pubkey.from_string("TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb")
NATIVE_MINT = Pubkey.from_string("So11111111111111111111111111111111111111112")

_UPDATE_QUOTE_SIGNING = 3
_MAKER_DEPOSIT = 4
_MAKER_WITHDRAW = 5
_FUND_POSITION = 9
_FUND_VAULT_POSITION = 43
_WITHDRAW_POSITION_FUNDS = 81


def maker_pda(owner: Pubkey, program_id: Pubkey = ACTA_PROGRAM_ID) -> Pubkey:
    return Pubkey.find_program_address([b"maker", bytes(owner)], program_id)[0]


def position_pda(order_id: bytes, program_id: Pubkey = ACTA_PROGRAM_ID) -> Pubkey:
    return Pubkey.find_program_address([b"position", order_id], program_id)[0]


def token_account(owner: Pubkey, mint: Pubkey, token_program: Pubkey) -> Pubkey:
    seeds = [bytes(owner), bytes(token_program), bytes(mint)]
    return Pubkey.find_program_address(seeds, ASSOCIATED_TOKEN_PROGRAM)[0]


def create_token_account(
    payer: Pubkey, owner: Pubkey, mint: Pubkey, token_program: Pubkey
) -> Instruction:
    """Create the owner's associated token account if it does not exist."""
    return Instruction(
        ASSOCIATED_TOKEN_PROGRAM,
        bytes([1]),
        [
            _signer(payer),
            _writable(token_account(owner, mint, token_program)),
            _readonly(owner),
            _readonly(mint),
            _readonly(SYSTEM_PROGRAM),
            _readonly(token_program),
            _readonly(RENT_SYSVAR),
        ],
    )


def maker_deposit(
    owner: Pubkey,
    mint: Pubkey,
    amount: int,
    *,
    token_program: Pubkey = TOKEN_PROGRAM,
    fee_payer: Pubkey | None = None,
    program_id: Pubkey = ACTA_PROGRAM_ID,
) -> list[Instruction]:
    """Move tokens from the owner's token account into the maker's trading balance."""
    maker = maker_pda(owner, program_id)
    payer = fee_payer or owner
    deposit = Instruction(
        program_id,
        _amount(_MAKER_DEPOSIT, amount),
        [
            _signer(owner),
            _readonly(maker),
            _writable(token_account(owner, mint, token_program)),
            _writable(token_account(maker, mint, token_program)),
            _readonly(token_program),
        ],
    )
    return [
        create_token_account(payer, owner, mint, token_program),
        create_token_account(payer, maker, mint, token_program),
        deposit,
    ]


def wrap_sol(owner: Pubkey, lamports: int, *, fee_payer: Pubkey | None = None) -> list[Instruction]:
    """Turn native SOL into wSOL in the owner's token account.

    Put it before an instruction that spends wSOL.
    """
    wrapped = token_account(owner, NATIVE_MINT, TOKEN_PROGRAM)
    return [
        create_token_account(fee_payer or owner, owner, NATIVE_MINT, TOKEN_PROGRAM),
        Instruction(
            SYSTEM_PROGRAM,
            (2).to_bytes(4, "little") + _u64(lamports),
            [_signer(owner), _writable(wrapped)],
        ),
        Instruction(TOKEN_PROGRAM, bytes([17]), [_writable(wrapped)]),
    ]


def maker_deposit_sol(
    owner: Pubkey,
    lamports: int,
    *,
    fee_payer: Pubkey | None = None,
    program_id: Pubkey = ACTA_PROGRAM_ID,
) -> list[Instruction]:
    """Wrap native SOL and deposit it."""
    account, *wrap = wrap_sol(owner, lamports, fee_payer=fee_payer)
    _, custody, deposit = maker_deposit(
        owner, NATIVE_MINT, lamports, fee_payer=fee_payer, program_id=program_id
    )
    return [account, custody, *wrap, deposit]


def maker_withdraw(
    owner: Pubkey,
    mint: Pubkey,
    amount: int,
    *,
    token_program: Pubkey = TOKEN_PROGRAM,
    fee_payer: Pubkey | None = None,
    program_id: Pubkey = ACTA_PROGRAM_ID,
) -> list[Instruction]:
    """Move tokens from the maker's trading balance to the owner's token account.

    SOL arrives as wSOL; close the token account to unwrap it.
    """
    maker = maker_pda(owner, program_id)
    withdraw = Instruction(
        program_id,
        _amount(_MAKER_WITHDRAW, amount),
        [
            _signer(owner),
            _writable(maker),
            _writable(token_account(maker, mint, token_program)),
            _writable(token_account(owner, mint, token_program)),
            _readonly(token_program),
        ],
    )
    return [create_token_account(fee_payer or owner, owner, mint, token_program), withdraw]


def update_quote_signing_key(
    owner: Pubkey, new_key: Pubkey, *, program_id: Pubkey = ACTA_PROGRAM_ID
) -> Instruction:
    return Instruction(
        program_id,
        bytes([_UPDATE_QUOTE_SIGNING]) + bytes(new_key),
        [AccountMeta(owner, True, False), _writable(maker_pda(owner, program_id))],
    )


def fund_position(
    holder: Pubkey,
    position: Pubkey,
    market: Pubkey,
    position_type: PositionType,
    *,
    underlying_mint: Pubkey,
    quote_mint: Pubkey,
    underlying_token_program: Pubkey = TOKEN_PROGRAM,
    quote_token_program: Pubkey = TOKEN_PROGRAM,
    fee_payer: Pubkey | None = None,
    program_id: Pubkey = ACTA_PROGRAM_ID,
) -> list[Instruction]:
    """Exercise a bought physical option by depositing its settlement leg.

    SOL must already be wrapped: put `wrap_sol` first.
    """
    mint, token_program = _settlement_asset(
        position_type, underlying_mint, quote_mint, underlying_token_program, quote_token_program
    )
    payer = fee_payer or holder
    return [
        create_token_account(payer, holder, mint, token_program),
        create_token_account(payer, position, mint, token_program),
        _position_funds(_FUND_POSITION, holder, position, market, mint, token_program, program_id),
    ]


def fund_vault_position(
    operator: Pubkey,
    vault: Pubkey,
    position: Pubkey,
    market: Pubkey,
    position_type: PositionType,
    *,
    underlying_mint: Pubkey,
    quote_mint: Pubkey,
    underlying_token_program: Pubkey = TOKEN_PROGRAM,
    quote_token_program: Pubkey = TOKEN_PROGRAM,
    fee_payer: Pubkey | None = None,
    program_id: Pubkey = ACTA_PROGRAM_ID,
) -> list[Instruction]:
    """Exercise a physical option a vault bought, from the vault's own balance.

    Send it before expiry. The operator signs: the vault's primary delegate or governance.
    """
    mint, token_program = _settlement_asset(
        position_type, underlying_mint, quote_mint, underlying_token_program, quote_token_program
    )
    fund = Instruction(
        program_id,
        bytes([_FUND_VAULT_POSITION]),
        [
            AccountMeta(operator, True, False),
            _readonly(vault),
            _writable(position),
            _readonly(market),
            _writable(token_account(vault, mint, token_program)),
            _writable(token_account(position, mint, token_program)),
            _readonly(mint),
            _readonly(token_program),
        ],
    )
    return [create_token_account(fee_payer or operator, position, mint, token_program), fund]


def withdraw_position_funds(
    holder: Pubkey,
    position: Pubkey,
    market: Pubkey,
    position_type: PositionType,
    *,
    underlying_mint: Pubkey,
    quote_mint: Pubkey,
    underlying_token_program: Pubkey = TOKEN_PROGRAM,
    quote_token_program: Pubkey = TOKEN_PROGRAM,
    fee_payer: Pubkey | None = None,
    program_id: Pubkey = ACTA_PROGRAM_ID,
) -> list[Instruction]:
    """Take a settlement deposit back before expiry."""
    mint, token_program = _settlement_asset(
        position_type, underlying_mint, quote_mint, underlying_token_program, quote_token_program
    )
    return [
        create_token_account(fee_payer or holder, holder, mint, token_program),
        _position_funds(
            _WITHDRAW_POSITION_FUNDS, holder, position, market, mint, token_program, program_id
        ),
    ]


def _settlement_asset(
    position_type: PositionType,
    underlying_mint: Pubkey,
    quote_mint: Pubkey,
    underlying_program: Pubkey,
    quote_program: Pubkey,
) -> tuple[Pubkey, Pubkey]:
    if position_type is PositionType.COVERED_CALL:
        return quote_mint, quote_program
    if position_type is PositionType.CASH_SECURED_PUT:
        return underlying_mint, underlying_program
    raise ValueError("only single physical options take a settlement deposit")


def _position_funds(
    kind: int,
    holder: Pubkey,
    position: Pubkey,
    market: Pubkey,
    mint: Pubkey,
    token_program: Pubkey,
    program_id: Pubkey,
) -> Instruction:
    return Instruction(
        program_id,
        bytes([kind]),
        [
            _signer(holder),
            _readonly(maker_pda(holder, program_id)),
            _writable(position),
            _readonly(market),
            _writable(token_account(holder, mint, token_program)),
            _writable(token_account(position, mint, token_program)),
            _readonly(token_program),
        ],
    )


def _amount(kind: int, amount: int) -> bytes:
    return bytes([kind]) + _u64(amount)


def _u64(amount: int) -> bytes:
    if not 0 < amount <= U64_MAX:
        raise ValueError("amount must be a positive u64")
    return amount.to_bytes(8, "little")


def _signer(key: Pubkey) -> AccountMeta:
    return AccountMeta(key, True, True)


def _writable(key: Pubkey) -> AccountMeta:
    return AccountMeta(key, False, True)


def _readonly(key: Pubkey) -> AccountMeta:
    return AccountMeta(key, False, False)
