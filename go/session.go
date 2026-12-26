package acta

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

const (
	protocolVersion   = "1.0.0"
	maxFrameBytes     = 2 << 20
	maxPageSize       = 200
	defaultBuffer     = 4096
	minBuffer         = 3 // Gap, Ready or Disconnected, and the event that did not fit
	maxBatchQuotes    = 50
	maxMessageBytes   = 32 * 1024
	maxBadSignatures  = 3
	dialTimeout       = 10 * time.Second
	setupTimeout      = 15 * time.Second
	writeTimeout      = 5 * time.Second
	pingInterval      = 30 * time.Second
	pingTimeout       = 10 * time.Second
	reconnectDelay    = 250 * time.Millisecond
	maxReconnectDelay = 5 * time.Second
)

var fatalCodes = []string{
	"blacklisted", "invalid_signature", "maker_not_registered", "maker_unregistered",
	"operator_mismatch", "session_replaced", "unsupported_protocol_version",
	"vault_operator_unauthorized",
}

var subscriptionChanges = []string{
	"Subscribe", "Unsubscribe", "AddMints", "RemoveMints", "AddChannels", "RemoveChannels",
}

var (
	// ErrNotReady means nothing was sent: the session is reconnecting or at a newer epoch.
	ErrNotReady = errors.New("session is not ready")
	// ErrUnknownOutcome means a message may have been sent and may have taken effect. It also
	// matches a RequestError with Delivery "unknown".
	ErrUnknownOutcome = errors.New("request outcome is unknown")
)

// SessionError ended the session for good; it will not reconnect. Code is the server's error code.
type SessionError struct{ Code, Message string }

func (e *SessionError) Error() string { return e.Code + ": " + e.Message }

// RequestError is the server's refusal of a request.
type RequestError struct {
	Code string
	Data json.RawMessage
	// Delivery is "unknown" when a submission may still execute, "not_forwarded" when it will not,
	// and "not_applicable" for other requests.
	Delivery string
}

func (e *RequestError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Data) }

func (e *RequestError) Is(target error) bool {
	return target == ErrUnknownOutcome && e.Delivery == "unknown"
}

// ErrorAction is what to do after a refusal.
type ErrorAction string

const (
	// ActionRetry means send the same request again after a pause.
	ActionRetry ErrorAction = "retry"
	// ActionReauthenticate means log in again, then resend. The session logs in by itself.
	ActionReauthenticate ErrorAction = "reauthenticate"
	// ActionRefresh means read fresh state and build a new request.
	ActionRefresh ErrorAction = "refresh"
	// ActionReconcile means the request may have taken effect. Look up its status first.
	ActionReconcile ErrorAction = "reconcile"
	// ActionFixRequest means the request is invalid. Change it before you send it again.
	ActionFixRequest ErrorAction = "fix_request"
	// ActionStop means no resend succeeds until the venue, market or account changes.
	ActionStop ErrorAction = "stop"
)

// Action is what to do next. It is ActionStop for a code this version does not know.
func (e *RequestError) Action() ErrorAction {
	if e.Delivery == "unknown" {
		return ActionReconcile
	}
	name := e.Code
	var reason string
	if json.Unmarshal(e.Data, &reason) == nil && reason != "" {
		name += "." + reason
	}
	switch name {
	case "rate_limited", "server_overloaded", "server_busy", "internal_error",
		"temporarily_unavailable", "hello_timeout", "too_many_auth_attempts",
		"vault_authorization_unavailable", "ladder_strike_source_unavailable", "resource_limit",
		"tx_build_failed", "sponsored_tx_not_ready", "vault_projection_unavailable",
		"vault_swap_oracle_stale", "vault_swap_route_unavailable", "vault_swap_service_unavailable",
		"OracleNotReady", "OraclePriceStale", "OraclePriceNotReady", "MarketMetadataIncomplete",
		"TokenMetadataIncomplete", "InternalError", "KernelNotAvailable", "ServerShuttingDown",
		"RateLimited", "RateLimit.too_many_active_rfqs_per_taker",
		"RateLimit.too_many_active_rfqs_total", "Cap.caps_unavailable", "Invite.internal_error",
		"Claim.internal_error":
		return ActionRetry
	case "session_expired", "session_conflict", "auth_timeout", "vault_auth_required",
		"vault_session_invalidated", "vault_authorization_failed", "Unauthenticated":
		return ActionReauthenticate
	case "rfq_closed", "quote_refresh_required", "caps_authority_unavailable",
		"vault_swap_quote_expired", "vault_swap_signed_tx_rejected", "QuoteExpired",
		"SignatureTimeout", "QuoteNotFound", "UnknownOrder", "RfqNotFound", "RfqNotActive":
		return ActionRefresh
	case "duplicate_rfq_id", "duplicate_quote", "kernel_timeout", "order_already_submitted",
		"QuoteLocked", "RfqAlreadyLocked", "RateLimit.too_many_failed_orders_per_rfq":
		return ActionReconcile
	case "parse_error", "too_many_parse_errors", "hello_required", "hello_already_sent",
		"time_overflow", "batch_quotes_too_large", "already_authenticated", "challenge_not_issued",
		"challenge_mismatch", "pubkey_mismatch", "invalid_signature", "operator_mismatch",
		"vault_auth_not_started", "vault_resume_not_supported", "invalid_vault_subscription",
		"subscription_scope_too_large", "mint_not_in_scope", "invalid_limit", "invalid_cursor",
		"invalid_timeout", "market_not_found", "invalid_strike_notional", "insufficient_collateral",
		"invalid_quantity_size_rule", "package_not_allowed", "invalid_strikes",
		"package_invalid_strikes", "package_premium_invalid", "quote_identity_mismatch",
		"invalid_vault_counterparty", "invalid_signed_tx", "invalid_amount", "vault_mismatch",
		"vault_swap_invalid_amount", "vault_swap_idempotency_conflict", "Cap", "Invite.invalid_code",
		"Claim.invalid_format", "Claim.code_taken", "Claim.reserved", "QuoteExpiryTooShort",
		"InvalidStrike", "InvalidValidUntil", "OrderIdMismatch", "InvalidPositionType",
		"InvalidMarket", "WrongEndpoint":
		return ActionFixRequest
	default:
		return ActionStop
	}
}

// Event is a Frame, Ready, Disconnected or Gap.
type Event interface{ event() }

// Frame is one server message. Ignore the types you do not handle.
//
// Decode its Data into the struct named after its Type:
//
//	var update acta.QuoteUpdate
//	err := frame.Decode(&update)
//
// MarketCreated decodes into MarketInfo and Error into ServerError. Data has every field the server
// sent, for types and fields this version does not know.
type Frame struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// Ready means logged in and subscribed. The recovery reads arrived just before it.
type Ready struct{ Epoch uint64 }

// Disconnected means the connection dropped and the session is reconnecting.
type Disconnected struct{ Reason error }

// Gap means messages were lost. Read your quotes and the open RFQs again before you rely on local
// state. If a Ready or Disconnected was among them, the newest one follows the Gap.
type Gap struct{}

func (Frame) event()        {}
func (Ready) event()        {}
func (Disconnected) event() {}
func (Gap) event()          {}

// Decode unmarshals the frame's data.
func (f Frame) Decode(into any) error { return json.Unmarshal(f.Data, into) }

type Role uint8

const (
	// Maker receives RFQs and sends quotes.
	Maker Role = iota
	// MakerData reads quotes, positions and limits.
	MakerData
	// VaultOperator quotes for Config.Vault.
	VaultOperator
)

// Shapes are the packages a session wants RFQs for.
type Shapes struct {
	PhysicalSingle bool       `json:"physical_single"`
	Collar         bool       `json:"collar"`
	Cash           CashShapes `json:"cash"`
}

// CashShapes is type "none", the default, or "legs" with all three limits.
type CashShapes struct {
	Type     string `json:"type"`
	MinLegs  int    `json:"min_legs,omitempty"`
	MaxLegs  int    `json:"max_legs,omitempty"`
	MaxRatio int    `json:"max_ratio,omitempty"`
}

func (c CashShapes) MarshalJSON() ([]byte, error) {
	type wire CashShapes
	c.Type = cmp.Or(c.Type, "none")
	return json.Marshal(wire(c))
}

func (c CashShapes) valid() bool {
	if c.Type != "legs" {
		return c.Type == "" || c.Type == "none"
	}
	return 1 <= c.MinLegs && c.MinLegs <= c.MaxLegs && c.MaxLegs <= maxLegs &&
		1 <= c.MaxRatio && c.MaxRatio <= maxRatio
}

var (
	// AllShapes is every package the venue trades.
	AllShapes = Shapes{true, true, CashShapes{"legs", 1, maxLegs, maxRatio}}
	// PhysicalShapes is single physical options only.
	PhysicalShapes = Shapes{PhysicalSingle: true}
)

type Config struct {
	URL    string
	Role   Role
	Signer Signer
	// MakerOwner is required for Maker and MakerData.
	MakerOwner solana.PublicKey
	// Vault is required for VaultOperator.
	Vault solana.PublicKey
	// Shapes defaults to AllShapes.
	Shapes *Shapes
	// UnderlyingMints and QuoteMints limit the RFQs of a Maker. Empty means all.
	UnderlyingMints []solana.PublicKey
	QuoteMints      []solana.PublicKey
	// KeepQuotesOnDisconnect leaves your quotes live when the connection drops.
	KeepQuotesOnDisconnect bool
	// ClientName and ClientVersion name your bot to the venue. They default to this SDK's.
	ClientName    string
	ClientVersion string
	// ProgramID defaults to the Acta program.
	ProgramID solana.PublicKey
	// Buffer is how many events may wait for the reader before a Gap. Default 4096, at least 3.
	Buffer int
	// PingInterval and PingTimeout find a dead connection. They default to 30 and 10 seconds.
	PingInterval time.Duration
	PingTimeout  time.Duration
}

type pending struct {
	answer  chan Frame
	publish bool
}

// Session is one logged-in connection that reconnects until its context ends.
type Session struct {
	config        Config
	owner         solana.PublicKey
	url           string
	events        chan Event
	done          chan struct{}
	err           error
	badSignatures int

	publishing sync.Mutex

	mu       sync.Mutex
	conn     *websocket.Conn
	epoch    uint64
	window   QuoteWindow
	pending  map[string]pending
	decimals map[solana.PublicKey]uint8
	wanted   Subscribe
}

// Connect starts a session. Cancel ctx to end it.
func Connect(ctx context.Context, config Config) (*Session, error) {
	s := &Session{
		config:   config,
		owner:    config.MakerOwner,
		done:     make(chan struct{}),
		pending:  map[string]pending{},
		decimals: map[solana.PublicKey]uint8{},
	}
	if config.Signer == nil {
		return nil, errors.New("config needs a signer")
	}
	base, err := baseURL(config.URL)
	if err != nil {
		return nil, err
	}
	var channels []string
	switch config.Role {
	case Maker:
		s.url, channels = base+"/maker", []string{"rfqs"}
	case MakerData:
		s.url = base + "/maker/data"
	case VaultOperator:
		s.url, channels = base+"/vault", []string{"vaults"}
		s.owner = config.Signer.PublicKey()
		if config.Vault.IsZero() {
			return nil, errors.New("config needs a vault")
		}
		if len(config.UnderlyingMints)+len(config.QuoteMints) > 0 {
			return nil, errors.New("a vault session cannot limit its mints")
		}
	default:
		return nil, fmt.Errorf("unknown role %d", config.Role)
	}
	if s.owner.IsZero() {
		return nil, errors.New("config needs a maker owner")
	}
	shapes := AllShapes
	if config.Shapes != nil {
		shapes = *config.Shapes
	}
	if !shapes.Cash.valid() {
		return nil, fmt.Errorf(
			`cash shapes need type "none", or "legs" with 1 <= min <= max <= %d legs and ratio 1 to %d`,
			maxLegs, maxRatio)
	}
	s.wanted = Subscribe{
		Shapes:          shapes,
		Channels:        channels,
		UnderlyingMints: scopeOf(config.UnderlyingMints),
		QuoteMints:      scopeOf(config.QuoteMints),
	}
	if config.ProgramID.IsZero() {
		s.config.ProgramID = ProgramID
	}
	s.config.ClientName = cmp.Or(config.ClientName, "acta-go")
	s.config.ClientVersion = cmp.Or(config.ClientVersion, "0.1.0")
	if config.PingInterval <= 0 {
		s.config.PingInterval = pingInterval
	}
	if config.PingTimeout <= 0 {
		s.config.PingTimeout = pingTimeout
	}
	if config.Buffer <= 0 {
		config.Buffer = defaultBuffer
	}
	s.events = make(chan Event, max(config.Buffer, minBuffer))
	go s.run(ctx)
	return s, nil
}

// Events delivers every message and state change to one reader. It closes when the session ends.
func (s *Session) Events() <-chan Event { return s.events }

// Err is why the session ended, once Events is closed. It is nil when the context ended it.
func (s *Session) Err() error {
	select {
	case <-s.done:
		return s.err
	default:
		return nil
	}
}

// Epoch is the current epoch, or false while the session is not ready.
func (s *Session) Epoch() (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch, s.conn != nil
}

// Window is the venue's quote limits from the last login.
func (s *Session) Window() QuoteWindow {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.window
}

// BindRfq checks an RfqBroadcast frame with mint decimals from the venue's token list.
func (s *Session) BindRfq(ctx context.Context, frame Frame) (*RfqBinding, error) {
	var rfq RfqBroadcast
	if err := frame.Decode(&rfq); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrQuote, err)
	}
	market := rfq.MarketDescriptor
	underlying, quote, known := s.mintDecimals(market)
	if !known && market != (MarketDescriptor{}) {
		tokens, err := RequestAll[token](ctx, s, "GetTokens", "tokens", nil)
		if err != nil {
			return nil, err
		}
		s.learn(tokens)
		if underlying, quote, known = s.mintDecimals(market); !known {
			return nil, quoteError("a mint is not in the venue token list")
		}
	}
	return BindRfq(rfq, underlying, quote, s.config.ProgramID)
}

// Quote sends a signed quote. Its result arrives as QuoteUpdate frames. ErrUnknownOutcome means
// the connection failed during the write, so the quote may be live.
func (s *Session) Quote(ctx context.Context, quote *Quote, epoch uint64) error {
	return s.sendInEpoch(ctx, "Quote", quote, epoch)
}

// ReplaceQuote replaces one of your live quotes on the same RFQ.
func (s *Session) ReplaceQuote(
	ctx context.Context, quote *Quote, replacedOrderID string, epoch uint64,
) error {
	return s.sendInEpoch(ctx, "ReplaceQuote", struct {
		*Quote
		ReplacedOrderID string `json:"replaced_order_id"`
	}{quote, replacedOrderID}, epoch)
}

// BatchQuotes sends at most 50 quotes in one message.
func (s *Session) BatchQuotes(ctx context.Context, quotes []*Quote, epoch uint64) error {
	if len(quotes) > maxBatchQuotes {
		return fmt.Errorf("a batch of %d quotes is over the limit of %d", len(quotes), maxBatchQuotes)
	}
	return s.sendInEpoch(ctx, "BatchQuotes", map[string]any{"quotes": quotes}, epoch)
}

// SendIndicativePrices answers an IndicativePricesRequest frame.
func (s *Session) SendIndicativePrices(
	ctx context.Context, prices IndicativePricesResponse, epoch uint64,
) error {
	prices.Prices = append([]IndicativeStrikePrice{}, prices.Prices...)
	return s.sendInEpoch(ctx, "IndicativePricesResponse", prices, epoch)
}

func (s *Session) CancelQuote(ctx context.Context, rfqID string) error {
	_, err := s.Request(ctx, "CancelQuote", map[string]any{"rfq_id": rfqID})
	return err
}

// CancelAllQuotes cancels your quotes on one market, or on all when market is nil.
func (s *Session) CancelAllQuotes(ctx context.Context, market *solana.PublicKey) error {
	data := map[string]any{"market_pda": Filter[solana.PublicKey]{market}}
	_, err := s.Request(ctx, "CancelAllQuotes", data)
	return err
}

// Request sends a request and waits for its answer, five seconds unless ctx has a deadline. data is
// the struct named after the request, such as AcceptQuote, or a map with its wire fields.
//
// It keeps the request_id in data, or makes one. To repeat a request after ErrUnknownOutcome, send
// the same id. A Subscribe, Unsubscribe, AddMints, RemoveMints, AddChannels or RemoveChannels that
// succeeds is restored after each reconnect.
func (s *Session) Request(ctx context.Context, kind string, data any) (Frame, error) {
	conn, err := s.connection(nil)
	if err != nil {
		return Frame{}, err
	}
	if _, limited := ctx.Deadline(); !limited {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, writeTimeout)
		defer cancel()
	}
	frame, err := s.request(ctx, conn, kind, data, false)
	if err == nil && slices.Contains(subscriptionChanges, kind) {
		s.mu.Lock()
		s.wanted.apply(kind, data)
		s.mu.Unlock()
	}
	return frame, err
}

// RequestAll collects the list `key` over every page of a list request, in 15 seconds unless ctx has
// a deadline:
//
//	open := acta.GetPositions{Status: acta.Only([]string{"open"})}
//	rows, err := acta.RequestAll[acta.PositionInfo](ctx, session, "GetPositions", "positions", open)
func RequestAll[T any](
	ctx context.Context, s *Session, kind, key string, data any,
) ([]T, error) {
	conn, err := s.connection(nil)
	if err != nil {
		return nil, err
	}
	if _, limited := ctx.Deadline(); !limited {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, setupTimeout)
		defer cancel()
	}
	return readPages[T](ctx, s, conn, kind, key, data, false)
}

func (s *Session) connection(epoch *uint64) (*websocket.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return nil, ErrNotReady
	}
	if epoch != nil && *epoch != s.epoch {
		return nil, fmt.Errorf("%w: epoch %d is over, now %d", ErrNotReady, *epoch, s.epoch)
	}
	return s.conn, nil
}

func (s *Session) sendInEpoch(ctx context.Context, kind string, data any, epoch uint64) error {
	conn, err := s.connection(&epoch)
	if err != nil {
		return err
	}
	return send(ctx, conn, kind, data)
}

func (s *Session) run(ctx context.Context) {
	defer close(s.events)
	defer close(s.done)
	delay := reconnectDelay
	for {
		started := time.Now()
		err := s.serve(ctx)
		s.disconnect()
		if ctx.Err() != nil {
			return
		}
		var final *SessionError
		if errors.As(err, &final) {
			if final.Code == "invalid_signature" {
				s.badSignatures++
			}
			if final.Code != "invalid_signature" || s.badSignatures == maxBadSignatures {
				s.err = final
				return
			}
		}
		if time.Since(started) >= maxReconnectDelay {
			delay = reconnectDelay
		}
		s.publish(Disconnected{err})
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(float64(delay) * (0.8 + 0.4*rand.Float64()))):
		}
		delay = min(2*delay, maxReconnectDelay)
	}
}

func (s *Session) disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conn = nil
	for _, waiting := range s.pending {
		close(waiting.answer)
	}
	clear(s.pending)
}

func (s *Session) serve(ctx context.Context) error {
	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	defer cancelDial()
	conn, _, err := websocket.Dial(dialCtx, s.url, nil)
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(maxFrameBytes)
	setupCtx, cancelSetup := context.WithTimeout(ctx, setupTimeout)
	defer cancelSetup()
	if err := s.login(setupCtx, conn); err != nil {
		return err
	}
	s.badSignatures = 0
	ctx, cancel := context.WithCancel(ctx)
	failed := make(chan error, 3)
	var tasks sync.WaitGroup
	tasks.Go(func() { failed <- s.read(ctx, conn) })
	tasks.Go(func() { failed <- s.keepAlive(ctx, conn) })
	tasks.Go(func() {
		recoverCtx, cancel := context.WithTimeout(ctx, setupTimeout)
		defer cancel()
		if err := s.recover(recoverCtx, conn); err != nil {
			failed <- err
			return
		}
		s.mu.Lock()
		s.conn = conn
		s.epoch++
		epoch := s.epoch
		s.mu.Unlock()
		s.publish(Ready{epoch})
	})
	err = <-failed
	cancel()
	tasks.Wait()
	return err
}

func (s *Session) login(ctx context.Context, conn *websocket.Conn) error {
	onDisconnect := "cancel_quotes"
	if s.config.KeepQuotesOnDisconnect {
		onDisconnect = "keep_quotes"
	}
	err := send(ctx, conn, "Hello", map[string]any{
		"protocol_version": protocolVersion,
		"on_disconnect":    onDisconnect,
		"client_name":      s.config.ClientName,
		"client_version":   s.config.ClientVersion,
	})
	for err == nil {
		var frame Frame
		if frame, err = s.receive(ctx, conn); err != nil {
			break
		}
		s.publish(frame)
		switch frame.Type {
		case "Welcome":
			var window QuoteWindow
			if err = frame.Decode(&window); err != nil {
				break
			}
			s.mu.Lock()
			s.window = window
			s.mu.Unlock()
			if s.config.Role == VaultOperator {
				start := map[string]any{"operator": s.owner, "vault_pda": s.config.Vault}
				err = send(ctx, conn, "StartVaultAuth", start)
			} else {
				err = send(ctx, conn, "StartAuth", map[string]any{"pubkey": s.owner})
			}
		case "AuthRequest":
			err = s.answerChallenge(ctx, conn, frame)
		case "AuthSuccess", "VaultAuthSuccess":
			return nil
		}
	}
	return err
}

func (s *Session) answerChallenge(ctx context.Context, conn *websocket.Conn, frame Frame) error {
	var request struct {
		Challenge string `json:"challenge"`
	}
	err := frame.Decode(&request)
	if err == nil && s.config.Role == VaultOperator {
		err = checkVaultChallenge(request.Challenge, s.owner, s.config.Vault)
	} else if err == nil {
		err = checkMakerChallenge(request.Challenge)
	}
	if err != nil {
		return err
	}
	signature, err := signVerified(ctx, s.config.Signer, []byte(request.Challenge))
	if err != nil {
		return err
	}
	return send(ctx, conn, "AuthChallenge", map[string]any{
		"challenge": request.Challenge,
		"signature": signature,
		"pubkey":    s.owner,
	})
}

func (s *Session) recover(ctx context.Context, conn *websocket.Conn) error {
	if err := s.resubscribe(ctx, conn); err != nil {
		return err
	}
	read := func(kind, key string, data any) error {
		_, err := readPages[json.RawMessage](ctx, s, conn, kind, key, data, true)
		return err
	}
	openPositions := GetPositions{Status: Only([]string{"open", "funded"})}
	// A vault's governance may operate it without being its delegate. The venue then refuses the
	// reads of the vault's own quotes.
	allowed := func(err error) error {
		if s.config.Role == VaultOperator && cannotQuote(err) {
			return nil
		}
		return err
	}
	if s.config.Role == VaultOperator {
		if err := read("GetMyActiveRfqs", "rfqs", nil); err != nil {
			return err
		}
		if err := read("GetPositions", "positions", openPositions); err != nil {
			return err
		}
	}
	if s.config.Role != Maker {
		frame, err := s.request(ctx, conn, "GetMmSummary", Page{Limit: maxPageSize}, true)
		var rest *string
		if err == nil {
			_, rest, err = decodePage[json.RawMessage](frame.Data, "positions")
		}
		if err := allowed(err); err != nil {
			return err
		}
		if rest != nil {
			if err := read("GetMakerPositions", "positions", openPositions); err != nil {
				return err
			}
			if err := read("GetMyCaps", "notional", nil); err != nil {
				return err
			}
			if err := read("GetMarketsForMaker", "markets", GetMarketsForMaker{}); err != nil {
				return err
			}
		} else if s.config.Role == MakerData {
			return nil
		}
	}
	if s.config.Role != MakerData {
		if err := allowed(read("GetActiveRfqs", "rfqs", nil)); err != nil {
			return err
		}
	}
	if err := allowed(read("GetMyQuotes", "quotes", GetMyQuotes{})); err != nil {
		return err
	}
	tokens, err := readPages[token](ctx, s, conn, "GetTokens", "tokens", nil, true)
	s.learn(tokens)
	return err
}

// cannotQuote reports that a vault's operator is its governance but not its delegate.
func cannotQuote(err error) bool {
	var refused *RequestError
	var data struct {
		Action string `json:"action"`
	}
	return errors.As(err, &refused) && refused.Code == "Unauthenticated" &&
		json.Unmarshal(refused.Data, &data) == nil && data.Action == "read_maker_data"
}

func (s *Session) resubscribe(ctx context.Context, conn *websocket.Conn) error {
	s.mu.Lock()
	wanted := s.wanted
	s.mu.Unlock()
	var extra []string
	switch s.config.Role {
	case MakerData:
		return nil
	case Maker:
		current, err := readPages[string](ctx, s, conn, "GetSubscriptions", "channels", nil, false)
		if err != nil {
			return err
		}
		extra = without(current, wanted.Channels)
	case VaultOperator:
		if !slices.Contains(wanted.Channels, "vaults") {
			extra = []string{"vaults"}
		}
	}
	if len(extra) > 0 {
		data := ChannelChange{Channels: extra}
		if _, err := s.request(ctx, conn, "Unsubscribe", data, false); err != nil {
			return err
		}
		if s.config.Role == VaultOperator {
			return nil
		}
	}
	_, err := s.request(ctx, conn, "Subscribe", wanted, false)
	return err
}

func (s *Session) read(ctx context.Context, conn *websocket.Conn) error {
	for {
		frame, err := s.receive(ctx, conn)
		if err != nil {
			return err
		}
		var id struct {
			RequestID string `json:"request_id"`
		}
		_ = frame.Decode(&id)
		s.mu.Lock()
		waiting, answered := s.pending[id.RequestID]
		delete(s.pending, id.RequestID)
		s.mu.Unlock()
		if answered {
			// The answer lets recovery end, and Ready must come after its frames.
			if frame.Type == "RfqCreated" || waiting.publish && frame.Type != "Reply" {
				s.publish(frame)
			}
			waiting.answer <- frame
			continue
		}
		if frame.Type == "AuthRequest" {
			if err := s.answerChallenge(ctx, conn, frame); err != nil {
				return err
			}
		}
		s.publish(frame)
	}
}

func (s *Session) receive(ctx context.Context, conn *websocket.Conn) (Frame, error) {
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return Frame{}, err
		}
		var frame Frame
		if json.Unmarshal(raw, &frame) != nil || frame.Type == "" {
			s.publish(Gap{})
			continue
		}
		return frame, checkControl(frame)
	}
}

func (s *Session) request(
	ctx context.Context, conn *websocket.Conn, kind string, data any, publish bool,
) (Frame, error) {
	body, err := wireFields(data)
	if err != nil {
		return Frame{}, fmt.Errorf("%s: %w", kind, err)
	}
	var id string
	if given, found := body["request_id"]; found {
		if err := json.Unmarshal(given, &id); err != nil {
			return Frame{}, fmt.Errorf("%s: request_id: %w", kind, err)
		}
	}
	id = cmp.Or(id, uuid.NewString())
	body["request_id"], _ = json.Marshal(id)
	waiting := pending{make(chan Frame, 1), publish}
	s.mu.Lock()
	_, taken := s.pending[id]
	if !taken {
		s.pending[id] = waiting
	}
	s.mu.Unlock()
	if taken {
		return Frame{}, fmt.Errorf("%s: request_id %s is still waiting for its answer", kind, id)
	}
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()
	if err := send(ctx, conn, kind, body); err != nil {
		return Frame{}, err
	}
	select {
	case <-ctx.Done():
		return Frame{}, fmt.Errorf("%s: %w: %w", kind, ErrUnknownOutcome, ctx.Err())
	case frame, ok := <-waiting.answer:
		if !ok {
			return Frame{}, fmt.Errorf("%s: %w: connection dropped", kind, ErrUnknownOutcome)
		}
		return frame, refusal(frame)
	}
}

// wireFields is a request's data as its JSON object.
func wireFields(data any) (map[string]json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	raw, err := json.Marshal(data)
	if err != nil || string(raw) == "null" {
		return fields, err
	}
	return fields, json.Unmarshal(raw, &fields)
}

func readPages[T any](
	ctx context.Context, s *Session, conn *websocket.Conn, kind, key string, data any,
	publish bool,
) ([]T, error) {
	fields, err := wireFields(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", kind, err)
	}
	var items []T
	seen := map[string]bool{}
	page := map[string]any{"limit": maxPageSize}
	for name, value := range fields {
		page[name] = value
	}
	page["cursor"] = Cursor{}
	for {
		frame, err := s.request(ctx, conn, kind, page, publish)
		if err != nil {
			return nil, err
		}
		part, next, err := decodePage[T](frame.Data, key)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", kind, err)
		}
		items = append(items, part...)
		if next == nil {
			return items, nil
		}
		if *next == "" || seen[*next] {
			return nil, fmt.Errorf("%s repeated a page cursor", kind)
		}
		seen[*next] = true
		page["cursor"] = Cursor{"after", *next}
	}
}

func decodePage[T any](data []byte, key string) (items []T, next *string, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, nil, err
	}
	for _, name := range []string{key, "next_cursor"} {
		if _, found := fields[name]; !found {
			return nil, nil, fmt.Errorf("the page has no %s", name)
		}
	}
	if err := json.Unmarshal(fields[key], &items); err != nil {
		return nil, nil, err
	}
	return items, next, json.Unmarshal(fields["next_cursor"], &next)
}

func (s *Session) publish(event Event) {
	s.publishing.Lock()
	defer s.publishing.Unlock()
	select {
	case s.events <- event:
		return
	default:
	}
	var state Event
	for dropping := true; dropping; {
		select {
		case dropped := <-s.events:
			switch dropped.(type) {
			case Ready, Disconnected:
				state = dropped
			}
		default:
			dropping = false
		}
	}
	s.events <- Gap{}
	if state != nil {
		s.events <- state
	}
	s.events <- event
}

type token struct {
	Mint     solana.PublicKey `json:"mint"`
	Decimals uint8            `json:"decimals"`
}

func (s *Session) learn(tokens []token) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, token := range tokens {
		s.decimals[token.Mint] = token.Decimals
	}
}

func (s *Session) mintDecimals(market MarketDescriptor) (underlying, quote uint8, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	underlying, hasUnderlying := s.decimals[market.UnderlyingMint]
	quote, hasQuote := s.decimals[market.QuoteMint]
	return underlying, quote, hasUnderlying && hasQuote
}

func send(ctx context.Context, conn *websocket.Conn, kind string, data any) error {
	message, err := json.Marshal(map[string]any{"type": kind, "data": data})
	if err != nil {
		return err
	}
	if len(message) > maxMessageBytes {
		return fmt.Errorf("%s is %d bytes, over the limit of %d", kind, len(message), maxMessageBytes)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The write closes the connection when its context ends, so it must not end with the caller's.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, message); err != nil {
		return fmt.Errorf("%s: %w: %w", kind, ErrUnknownOutcome, err)
	}
	return nil
}

func (s *Session) keepAlive(ctx context.Context, conn *websocket.Conn) error {
	ticker := time.NewTicker(s.config.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		pingCtx, cancel := context.WithTimeout(ctx, s.config.PingTimeout)
		err := conn.Ping(pingCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("ping: %w", err)
		}
	}
}

func (e ServerError) detail() (code, message string) {
	var generic struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(e.Data, &generic)
	if generic.Code == "" {
		return e.Type, generic.Message
	}
	return generic.Code, generic.Message
}

func refusal(frame Frame) error {
	if frame.Type != "Reply" {
		return nil
	}
	var reply struct {
		Result struct {
			Type     string      `json:"type"`
			Error    ServerError `json:"error"`
			Delivery string      `json:"delivery"`
		} `json:"result"`
	}
	if err := frame.Decode(&reply); err != nil {
		return err
	}
	if reply.Result.Type != "error" {
		return nil
	}
	code, _ := reply.Result.Error.detail()
	return &RequestError{code, reply.Result.Error.Data, reply.Result.Delivery}
}

func checkControl(frame Frame) error {
	var code, message string
	switch frame.Type {
	case "VersionMismatch":
		return &SessionError{"version_mismatch", string(frame.Data)}
	case "AuthError":
		var refused struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		_ = frame.Decode(&refused)
		code, message = refused.Reason, refused.Message
	case "Error":
		var failure ServerError
		_ = frame.Decode(&failure)
		if failure.Type == "ServerShuttingDown" {
			return errors.New("the server is shutting down")
		}
		if failure.Type != "Generic" {
			return nil
		}
		code, message = failure.detail()
	default:
		return nil
	}
	if slices.Contains(fatalCodes, code) {
		return &SessionError{code, message}
	}
	expired := code == "session_expired" || code == "vault_session_invalidated"
	if frame.Type == "AuthError" || expired {
		return fmt.Errorf("%s: %s", code, message)
	}
	return nil
}

func (m *MintScope) add(mints []solana.PublicKey) {
	if m.Type == "only" {
		m.Mints = with(m.Mints, mints)
	}
}

func (m *MintScope) remove(mints []solana.PublicKey) {
	if m.Type == "only" {
		m.Mints = without(m.Mints, mints)
	}
}

func scopeOf(mints []solana.PublicKey) MintScope {
	if len(mints) == 0 {
		return MintScope{Type: "all"}
	}
	return MintScope{"only", slices.Clone(mints)}
}

// apply records a change that the server accepted.
func (s *Subscribe) apply(kind string, data any) {
	raw, _ := json.Marshal(data)
	if kind == "Subscribe" {
		var next Subscribe
		_ = json.Unmarshal(raw, &next)
		next.RequestID = ""
		next.Channels = with(s.Channels, next.Channels)
		*s = next
		return
	}
	var change struct {
		Channels        []string           `json:"channels"`
		UnderlyingMints []solana.PublicKey `json:"underlying_mints"`
		QuoteMints      []solana.PublicKey `json:"quote_mints"`
	}
	_ = json.Unmarshal(raw, &change)
	switch kind {
	case "AddChannels":
		s.Channels = with(s.Channels, change.Channels)
	case "Unsubscribe", "RemoveChannels":
		s.Channels = without(s.Channels, change.Channels)
	case "AddMints":
		s.UnderlyingMints.add(change.UnderlyingMints)
		s.QuoteMints.add(change.QuoteMints)
	case "RemoveMints":
		s.UnderlyingMints.remove(change.UnderlyingMints)
		s.QuoteMints.remove(change.QuoteMints)
	}
}

func with[T comparable](items, added []T) []T {
	return append(slices.Clone(items), without(added, items)...)
}

func without[T comparable](items, removed []T) []T {
	kept := make([]T, 0, len(items))
	for _, item := range items {
		if !slices.Contains(removed, item) {
			kept = append(kept, item)
		}
	}
	return kept
}

func baseURL(text string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(text), "/")
	if rest, found := strings.CutPrefix(base, "http"); found {
		base = "ws" + rest
	}
	for _, path := range []string{"/maker/data", "/maker", "/vault"} {
		base = strings.TrimSuffix(base, path)
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme != "ws" && parsed.Scheme != "wss" || parsed.Host == "" {
		return "", fmt.Errorf("config needs a ws, wss, http or https URL, not %q", text)
	}
	return base, nil
}
