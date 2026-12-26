package acta

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/gagliardetto/solana-go"
)

// ProgramID is the Acta program on devnet and mainnet.
var ProgramID = solana.MustPublicKeyFromBase58("33Ezs5eoa16QyPW8wifnyz2nCyMEcq2crqkVBNjnTE8U")

var (
	// ErrChallenge means the server asked for a signature on something other than a login.
	ErrChallenge = errors.New("invalid authentication challenge")
	// ErrSignature means a signer returned a signature for a different key or message.
	ErrSignature = errors.New("signature does not match the signer's key")
)

// Signer signs with one Ed25519 key. Implement it for an HSM or a remote service.
type Signer interface {
	PublicKey() solana.PublicKey
	Sign(ctx context.Context, message []byte) (solana.Signature, error)
}

type keypairSigner struct {
	public solana.PublicKey
	sign   func(message []byte) []byte
}

// NewSigner signs with a key held in memory. Printing the signer does not show the key.
func NewSigner(key solana.PrivateKey) (Signer, error) {
	if err := key.Validate(); err != nil {
		return nil, err
	}
	return keypairSigner{key.PublicKey(), func(message []byte) []byte {
		return ed25519.Sign(ed25519.PrivateKey(key), message)
	}}, nil
}

// SignerFromFile reads a 64-byte Solana keypair JSON file.
func SignerFromFile(path string) (Signer, error) {
	key, err := solana.PrivateKeyFromSolanaKeygenFile(path)
	if err != nil {
		return nil, err
	}
	return NewSigner(key)
}

func (s keypairSigner) PublicKey() solana.PublicKey { return s.public }

func (s keypairSigner) Sign(_ context.Context, message []byte) (solana.Signature, error) {
	return solana.Signature(s.sign(message)), nil
}

func signVerified(ctx context.Context, signer Signer, message []byte) (solana.Signature, error) {
	signature, err := signer.Sign(ctx, message)
	if err != nil {
		return solana.Signature{}, fmt.Errorf("sign: %w", err)
	}
	if !signature.Verify(signer.PublicKey(), message) {
		return solana.Signature{}, ErrSignature
	}
	return signature, nil
}

// Order holds the fields an order id commits to.
type Order struct {
	ProgramID  solana.PublicKey
	IsTakerBuy bool
	Terms      ChainTerms
	Market     solana.PublicKey
	Quantity   uint64
	GrossPrice uint64
	ValidUntil uint64
	Maker      solana.PublicKey
	Taker      solana.PublicKey
	Nonce      uint64
}

func (o Order) preimage() []byte {
	out := append([]byte("ACTA"), make([]byte, 8)...)
	out = append(out, o.ProgramID[:]...)
	side := byte(0)
	if o.IsTakerBuy {
		side = 1
	}
	out = append(out, side, byte(o.Terms.PositionType))
	out = append(out, o.Market[:]...)
	for _, value := range []uint64{o.Terms.Strike, o.Quantity, o.GrossPrice, o.ValidUntil} {
		out = binary.LittleEndian.AppendUint64(out, value)
	}
	out = append(out, o.Maker[:]...)
	out = append(out, o.Taker[:]...)
	out = binary.LittleEndian.AppendUint64(out, o.Nonce)
	if o.Terms.PositionType == Structure || o.Terms.PositionType == Collar {
		out = append(out, o.Terms.Legs[:]...)
		out = append(out, byte(o.Terms.Payer))
	}
	return out
}

// ID is the message a quote signs.
func (o Order) ID() [32]byte { return sha256.Sum256(o.preimage()) }

const authPrefix = "Acta RFQ Authentication\n\nSign this message to authenticate your wallet.\n\n"

var nonceAndTime = regexp.MustCompile(
	`\ANonce: [0-9a-f]{64}\nIssued At: ([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z)\n\z`,
)

func checkMakerChallenge(challenge string) error {
	return checkChallenge(challenge, authPrefix, "")
}

func checkVaultChallenge(challenge string, operator, vault solana.PublicKey) error {
	prefix := fmt.Sprintf("%sWallet: %s\n", authPrefix, operator)
	return checkChallenge(challenge, prefix, fmt.Sprintf("\nVault: %s", vault))
}

func checkChallenge(challenge, prefix, suffix string) error {
	body, hasPrefix := strings.CutPrefix(challenge, prefix)
	body, hasSuffix := strings.CutSuffix(body, suffix)
	match := nonceAndTime.FindStringSubmatch(body)
	if !hasPrefix || !hasSuffix || match == nil {
		return ErrChallenge
	}
	if _, err := time.Parse("2006-01-02T15:04:05Z", match[1]); err != nil {
		return ErrChallenge
	}
	return nil
}
