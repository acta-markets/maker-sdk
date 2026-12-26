package acta

import (
	"encoding/binary"
	"errors"

	"github.com/gagliardetto/solana-go"
)

const (
	updateQuoteSigning    = 3
	makerDeposit          = 4
	makerWithdraw         = 5
	fundPosition          = 9
	fundVaultPosition     = 43
	withdrawPositionFunds = 81
)

// Asset is a mint and the token program that owns it.
type Asset struct {
	Mint         solana.PublicKey
	TokenProgram solana.PublicKey
}

// Builder makes the instructions that move funds. The maker owner signs them, or the vault's
// operator where a method names a vault.
type Builder struct {
	// ProgramID defaults to the Acta program.
	ProgramID solana.PublicKey
	// FeePayer pays for new token accounts. It defaults to the owner.
	FeePayer solana.PublicKey
}

func (b Builder) program() solana.PublicKey {
	if b.ProgramID.IsZero() {
		return ProgramID
	}
	return b.ProgramID
}

func (b Builder) payer(owner solana.PublicKey) solana.PublicKey {
	if b.FeePayer.IsZero() {
		return owner
	}
	return b.FeePayer
}

func pda(program solana.PublicKey, seeds ...[]byte) (solana.PublicKey, error) {
	key, _, err := solana.FindProgramAddress(seeds, program)
	return key, err
}

func (b Builder) MakerPDA(owner solana.PublicKey) (solana.PublicKey, error) {
	return pda(b.program(), []byte("maker"), owner[:])
}

func (b Builder) PositionPDA(orderID [32]byte) (solana.PublicKey, error) {
	return pda(b.program(), []byte("position"), orderID[:])
}

func tokenAccount(owner solana.PublicKey, asset Asset) (solana.PublicKey, error) {
	program := solana.SPLAssociatedTokenAccountProgramID
	return pda(program, owner[:], asset.TokenProgram[:], asset.Mint[:])
}

func createTokenAccount(payer, owner, account solana.PublicKey, asset Asset) solana.Instruction {
	return solana.NewInstruction(solana.SPLAssociatedTokenAccountProgramID, solana.AccountMetaSlice{
		signer(payer),
		writable(account),
		readonly(owner),
		readonly(asset.Mint),
		readonly(solana.SystemProgramID),
		readonly(asset.TokenProgram),
		readonly(solana.SysVarRentPubkey),
	}, []byte{1})
}

type makerAccounts struct{ maker, owned, custody solana.PublicKey }

func (b Builder) makerAccounts(owner solana.PublicKey, asset Asset) (a makerAccounts, err error) {
	if a.maker, err = b.MakerPDA(owner); err != nil {
		return a, err
	}
	if a.owned, err = tokenAccount(owner, asset); err != nil {
		return a, err
	}
	a.custody, err = tokenAccount(a.maker, asset)
	return a, err
}

// MakerDeposit moves tokens from the owner's token account into the maker's trading balance.
func (b Builder) MakerDeposit(
	owner solana.PublicKey, asset Asset, amount uint64,
) ([]solana.Instruction, error) {
	data, err := amountData(makerDeposit, amount)
	if err != nil {
		return nil, err
	}
	a, err := b.makerAccounts(owner, asset)
	if err != nil {
		return nil, err
	}
	return []solana.Instruction{
		createTokenAccount(b.payer(owner), owner, a.owned, asset),
		createTokenAccount(b.payer(owner), a.maker, a.custody, asset),
		solana.NewInstruction(b.program(), solana.AccountMetaSlice{
			signer(owner),
			readonly(a.maker),
			writable(a.owned),
			writable(a.custody),
			readonly(asset.TokenProgram),
		}, data),
	}, nil
}

// WrapSOL turns native SOL into wSOL in the owner's token account. Put it before an instruction that
// spends wSOL.
func (b Builder) WrapSOL(
	owner solana.PublicKey, lamports uint64,
) ([]solana.Instruction, error) {
	if lamports == 0 {
		return nil, errors.New("amount must be positive")
	}
	asset := Asset{solana.WrappedSol, solana.TokenProgramID}
	wrapped, err := tokenAccount(owner, asset)
	if err != nil {
		return nil, err
	}
	transfer := binary.LittleEndian.AppendUint64([]byte{2, 0, 0, 0}, lamports)
	return []solana.Instruction{
		createTokenAccount(b.payer(owner), owner, wrapped, asset),
		solana.NewInstruction(
			solana.SystemProgramID,
			solana.AccountMetaSlice{signer(owner), writable(wrapped)},
			transfer,
		),
		solana.NewInstruction(
			solana.TokenProgramID, solana.AccountMetaSlice{writable(wrapped)}, []byte{17},
		),
	}, nil
}

// MakerDepositSOL wraps native SOL and deposits it.
func (b Builder) MakerDepositSOL(
	owner solana.PublicKey, lamports uint64,
) ([]solana.Instruction, error) {
	wrap, err := b.WrapSOL(owner, lamports)
	if err != nil {
		return nil, err
	}
	deposit, err := b.MakerDeposit(owner, Asset{solana.WrappedSol, solana.TokenProgramID}, lamports)
	if err != nil {
		return nil, err
	}
	return []solana.Instruction{wrap[0], deposit[1], wrap[1], wrap[2], deposit[2]}, nil
}

// MakerWithdraw moves tokens from the maker's trading balance to the owner's token account.
// SOL arrives as wSOL; close the token account to unwrap it.
func (b Builder) MakerWithdraw(
	owner solana.PublicKey, asset Asset, amount uint64,
) ([]solana.Instruction, error) {
	data, err := amountData(makerWithdraw, amount)
	if err != nil {
		return nil, err
	}
	a, err := b.makerAccounts(owner, asset)
	if err != nil {
		return nil, err
	}
	return []solana.Instruction{
		createTokenAccount(b.payer(owner), owner, a.owned, asset),
		solana.NewInstruction(b.program(), solana.AccountMetaSlice{
			signer(owner),
			writable(a.maker),
			writable(a.custody),
			writable(a.owned),
			readonly(asset.TokenProgram),
		}, data),
	}, nil
}

// UpdateQuoteSigningKey changes the key that logs in and signs quotes.
func (b Builder) UpdateQuoteSigningKey(
	owner, newKey solana.PublicKey,
) (solana.Instruction, error) {
	maker, err := b.MakerPDA(owner)
	if err != nil {
		return nil, err
	}
	accounts := solana.AccountMetaSlice{solana.NewAccountMeta(owner, false, true), writable(maker)}
	data := append([]byte{updateQuoteSigning}, newKey[:]...)
	return solana.NewInstruction(b.program(), accounts, data), nil
}

// PositionRef names a single physical option you or your vault bought.
type PositionRef struct {
	Position   solana.PublicKey
	Market     solana.PublicKey
	Type       PositionType
	Underlying Asset
	Quote      Asset
}

func (r PositionRef) settlementAsset() (Asset, error) {
	switch r.Type {
	case CoveredCall:
		return r.Quote, nil
	case CashSecuredPut:
		return r.Underlying, nil
	default:
		return Asset{}, errors.New("only single physical options take a settlement deposit")
	}
}

// FundPosition exercises a bought physical option by depositing its settlement leg. SOL must
// already be wrapped: put WrapSOL first.
func (b Builder) FundPosition(
	holder solana.PublicKey, ref PositionRef,
) ([]solana.Instruction, error) {
	return b.positionFunds(fundPosition, holder, ref)
}

// FundVaultPosition exercises a physical option a vault bought, from the vault's own balance. Send
// it before expiry. The operator signs: the vault's primary delegate or governance.
func (b Builder) FundVaultPosition(
	operator, vault solana.PublicKey, ref PositionRef,
) ([]solana.Instruction, error) {
	asset, err := ref.settlementAsset()
	if err != nil {
		return nil, err
	}
	owned, err := tokenAccount(vault, asset)
	if err != nil {
		return nil, err
	}
	held, err := tokenAccount(ref.Position, asset)
	if err != nil {
		return nil, err
	}
	return []solana.Instruction{
		createTokenAccount(b.payer(operator), ref.Position, held, asset),
		solana.NewInstruction(b.program(), solana.AccountMetaSlice{
			solana.NewAccountMeta(operator, false, true),
			readonly(vault),
			writable(ref.Position),
			readonly(ref.Market),
			writable(owned),
			writable(held),
			readonly(asset.Mint),
			readonly(asset.TokenProgram),
		}, []byte{fundVaultPosition}),
	}, nil
}

// WithdrawPositionFunds takes a settlement deposit back before expiry.
func (b Builder) WithdrawPositionFunds(
	holder solana.PublicKey, ref PositionRef,
) ([]solana.Instruction, error) {
	return b.positionFunds(withdrawPositionFunds, holder, ref)
}

func (b Builder) positionFunds(
	kind byte, holder solana.PublicKey, ref PositionRef,
) ([]solana.Instruction, error) {
	asset, err := ref.settlementAsset()
	if err != nil {
		return nil, err
	}
	maker, err := b.MakerPDA(holder)
	if err != nil {
		return nil, err
	}
	owned, err := tokenAccount(holder, asset)
	if err != nil {
		return nil, err
	}
	held, err := tokenAccount(ref.Position, asset)
	if err != nil {
		return nil, err
	}
	payer := b.payer(holder)
	out := []solana.Instruction{createTokenAccount(payer, holder, owned, asset)}
	if kind == fundPosition {
		out = append(out, createTokenAccount(payer, ref.Position, held, asset))
	}
	return append(out, solana.NewInstruction(b.program(), solana.AccountMetaSlice{
		signer(holder),
		readonly(maker),
		writable(ref.Position),
		readonly(ref.Market),
		writable(owned),
		writable(held),
		readonly(asset.TokenProgram),
	}, []byte{kind})), nil
}

func amountData(kind byte, amount uint64) ([]byte, error) {
	if amount == 0 {
		return nil, errors.New("amount must be positive")
	}
	return binary.LittleEndian.AppendUint64([]byte{kind}, amount), nil
}

func signer(key solana.PublicKey) *solana.AccountMeta { return solana.NewAccountMeta(key, true, true) }
func writable(key solana.PublicKey) *solana.AccountMeta {
	return solana.NewAccountMeta(key, true, false)
}
func readonly(key solana.PublicKey) *solana.AccountMeta {
	return solana.NewAccountMeta(key, false, false)
}
