package acta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gagliardetto/solana-go"
)

var testChallenge = authPrefix + "Nonce: " + strings.Repeat("a", 64) +
	"\nIssued At: 2026-12-25T10:00:00Z\n"

type message struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// venue logs makers in and answers the recovery reads.
type venue struct {
	mu        sync.Mutex
	authError string
	logins    int
	received  []message
	onMessage func(send func(string, map[string]any), conn *websocket.Conn, m message)
	// refused are the requests to answer with an error.
	refused map[string]map[string]any
	// paged makes the summary incomplete.
	paged bool
}

func (v *venue) setAuthError(code string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.authError = code
}

func (v *venue) sent(kind string) (out []map[string]any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, m := range v.received {
		if m.Type == kind {
			out = append(out, m.Data)
		}
	}
	return out
}

func (v *venue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	ctx := r.Context()
	reply := func(kind string, data map[string]any) {
		_ = conn.Write(ctx, websocket.MessageText, must(json.Marshal(message{kind, data})))
	}
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var m message
		_ = json.Unmarshal(raw, &m)
		v.mu.Lock()
		v.received = append(v.received, m)
		authError := v.authError
		if m.Type == "StartAuth" {
			v.logins++
		}
		refusal, refused := v.refused[m.Type]
		v.mu.Unlock()
		if refused {
			reply("Reply", map[string]any{"request_id": m.Data["request_id"], "result": map[string]any{
				"type": "error", "delivery": "not_applicable", "error": refusal,
			}})
			continue
		}
		page := func(key string, items any, next any) map[string]any {
			return map[string]any{
				"request_id": m.Data["request_id"], key: items, "next_cursor": next,
			}
		}
		switch m.Type {
		case "Hello":
			reply("Welcome", map[string]any{
				"min_quote_validity_seconds": 100, "settlement_buffer_seconds": 90,
			})
		case "StartAuth":
			if authError != "" {
				reply("AuthError", map[string]any{"reason": authError, "message": "no"})
			} else {
				reply("AuthRequest", map[string]any{"challenge": testChallenge})
			}
		case "StartVaultAuth":
			head, body, _ := strings.Cut(testChallenge, "Nonce")
			reply("AuthRequest", map[string]any{"challenge": fmt.Sprintf(
				"%sWallet: %s\nNonce%s\nVault: %s", head, m.Data["operator"], body, m.Data["vault_pda"],
			)})
		case "AuthChallenge":
			pubkey := solana.MustPublicKeyFromBase58(m.Data["pubkey"].(string))
			signature := solana.MustSignatureFromBase58(m.Data["signature"].(string))
			challenge := m.Data["challenge"].(string)
			if !signature.Verify(pubkey, []byte(challenge)) {
				return
			}
			success := "AuthSuccess"
			if strings.Contains(challenge, "Vault") {
				success = "VaultAuthSuccess"
			}
			reply(success, map[string]any{"session_id": "s"})
		case "GetSubscriptions":
			reply("Subscriptions", page("channels", []string{"rfqs", "stats"}, nil))
		case "Subscribe", "Unsubscribe", "AddMints", "RemoveMints", "AddChannels", "RemoveChannels":
			reply("Reply", map[string]any{
				"request_id": m.Data["request_id"], "result": map[string]any{"type": "subscribed"},
			})
		case "GetActiveRfqs", "GetMyActiveRfqs":
			reply(strings.TrimPrefix(m.Type, "Get"), page("rfqs", []any{}, nil))
		case "GetPositions", "GetMakerPositions":
			reply(strings.TrimPrefix(m.Type, "Get"), page("positions", []any{}, nil))
		case "GetMmSummary":
			var next any
			if v.paged {
				next = "more"
			}
			reply("MmSummary", page("positions", []any{}, next))
		case "GetMyCaps":
			reply("MyCaps", page("notional", []any{}, nil))
		case "GetMarketsForMaker":
			reply("MakerMarkets", page("markets", []any{}, nil))
		case "GetMyQuotes":
			reply("MyQuotes", page("quotes", []any{}, nil))
			reply("QuoteUpdate", map[string]any{})
		case "GetTokens":
			mint, next := key(1), any("next")
			if m.Data["cursor"].(map[string]any)["type"] == "after" {
				mint, next = key(2), nil
			}
			reply("Tokens", page("tokens", []any{map[string]any{"mint": mint, "decimals": 6}}, next))
		default:
			if v.onMessage != nil {
				v.onMessage(reply, conn, m)
			}
		}
	}
}

func start(t *testing.T, v *venue, buffer int) (*Session, context.Context) {
	t.Helper()
	return startRole(t, v, Config{Buffer: buffer})
}

func startRole(t *testing.T, v *venue, config Config) (*Session, context.Context) {
	t.Helper()
	server := httptest.NewServer(v)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	signer := must(NewSigner(solana.NewWallet().PrivateKey))
	config.URL, config.MakerOwner = server.URL+"/maker", signer.PublicKey()
	if config.Signer == nil {
		config.Signer = signer
	}
	session := must(Connect(ctx, config))
	t.Cleanup(func() {
		cancel()
		<-session.done
		server.Close()
	})
	return session, ctx
}

func until[T Event](t *testing.T, session *Session) (found T, before []string) {
	t.Helper()
	for event := range session.Events() {
		if match, ok := event.(T); ok {
			return match, before
		}
		if frame, ok := event.(Frame); ok {
			before = append(before, frame.Type)
		}
	}
	t.Fatalf("the session ended: %v", session.Err())
	return found, before
}

func TestLoginRecoversStateBeforeReady(t *testing.T) {
	v := &venue{}
	session, ctx := start(t, v, 0)
	ready, frames := until[Ready](t, session)
	epoch, live := session.Epoch()
	equal(t, "epoch", []any{ready.Epoch, epoch, live}, []any{uint64(1), uint64(1), true})
	equal(t, "window", session.Window(), testWindow)
	equal(t, "frames", frames, []string{
		"Welcome", "AuthRequest", "AuthSuccess",
		"ActiveRfqs", "MyQuotes", "QuoteUpdate", "Tokens", "Tokens",
	})
	equal(t, "unsubscribed", v.sent("Unsubscribe")[0]["channels"], []any{"stats"})
	equal(t, "subscribed", v.sent("Subscribe")[0]["channels"], []any{"rfqs"})
	binding := must(session.BindRfq(ctx, Frame{
		Type: "RfqBroadcast", Data: must(json.Marshal(testRfq(testNow + 1000))),
	}))
	equal(t, "scale", binding.Scale, Scale{1_000_000, 6, 6})
	reads := len(v.sent("GetTokens"))
	_, err := session.BindRfq(ctx, Frame{Type: "RfqBroadcast", Data: []byte(`{"rfq_id":"open"}`)})
	if !errors.Is(err, ErrQuote) || !strings.Contains(err.Error(), "market descriptor") {
		t.Error("an rfq without its market:", err)
	}
	equal(t, "token reads", len(v.sent("GetTokens")), reads)
}

func TestAVaultOperatorLogsInToItsVault(t *testing.T) {
	v := &venue{}
	session, _ := startRole(t, v, Config{Role: VaultOperator, Vault: key(5)})
	_, frames := until[Ready](t, session)
	equal(t, "subscribed", v.sent("Subscribe")[0]["channels"], []any{"vaults"})
	equal(t, "frames", frames, []string{
		"Welcome", "AuthRequest", "VaultAuthSuccess", "MyActiveRfqs", "Positions", "MmSummary",
		"ActiveRfqs", "MyQuotes", "QuoteUpdate", "Tokens", "Tokens",
	})
}

func TestReconnectStartsANewEpochAndRefusesOldQuotes(t *testing.T) {
	v := &venue{onMessage: func(_ func(string, map[string]any), conn *websocket.Conn, m message) {
		if m.Type == "CancelQuote" {
			_ = conn.CloseNow()
		}
	}}
	session, ctx := start(t, v, 0)
	first, _ := until[Ready](t, session)
	if err := session.CancelQuote(ctx, "rfq"); !errors.Is(err, ErrUnknownOutcome) {
		t.Fatal(err)
	}
	until[Disconnected](t, session)
	if err := session.Quote(ctx, &Quote{}, first.Epoch); !errors.Is(err, ErrNotReady) {
		t.Fatal(err)
	}
	second, _ := until[Ready](t, session)
	equal(t, "epoch", second.Epoch, first.Epoch+1)
	if err := session.Quote(ctx, &Quote{}, first.Epoch); !errors.Is(err, ErrNotReady) {
		t.Fatal(err)
	}
	rfq := testRfq(testNow)
	quote := &Quote{RfqID: "new", Terms: rfq.Terms, Price: -1, Nonce: 7}
	if err := session.ReplaceQuote(ctx, quote, "old", second.Epoch); err != nil {
		t.Fatal(err)
	}
	must(RequestAll[json.RawMessage](ctx, session, "GetTokens", "tokens", nil))
	equal(t, "quotes", len(v.sent("Quote")), 0)
	sent := v.sent("ReplaceQuote")
	equal(t, "replaced", []any{sent[0]["rfq_id"], sent[0]["price"], sent[0]["replaced_order_id"]},
		[]any{"new", "-1", "old"})
}

func TestARefusedRequestReturnsItsCode(t *testing.T) {
	v := &venue{onMessage: func(reply func(string, map[string]any), _ *websocket.Conn, m message) {
		detail := map[string]any{"code": "rate_limited", "message": "slow"}
		reply("Reply", map[string]any{"request_id": m.Data["request_id"], "result": map[string]any{
			"type": "error", "delivery": "not_forwarded",
			"error": map[string]any{"type": "Generic", "data": detail},
		}})
	}}
	session, ctx := start(t, v, 0)
	until[Ready](t, session)
	var refused *RequestError
	if err := session.CancelAllQuotes(ctx, nil); !errors.As(err, &refused) {
		t.Fatal(err)
	}
	equal(t, "refusal", []string{refused.Code, refused.Delivery},
		[]string{"rate_limited", "not_forwarded"})
}

func TestAFinalRefusalEndsTheSession(t *testing.T) {
	logins := map[string]int{
		"blacklisted": 1, "maker_not_registered": 1, "maker_unregistered": 1, "operator_mismatch": 1,
		"session_replaced": 1, "unsupported_protocol_version": 1, "vault_operator_unauthorized": 1,
		"invalid_signature": 3,
	}
	for code, want := range logins {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			v := &venue{authError: code}
			session, _ := start(t, v, 0)
			equal(t, "code", ended(t, session), code)
			equal(t, "logins", v.logins, want)
		})
	}
}

func ended(t *testing.T, session *Session) string {
	t.Helper()
	for range session.Events() {
	}
	var final *SessionError
	if !errors.As(session.Err(), &final) {
		t.Fatal(session.Err())
	}
	return final.Code
}

func TestAnotherProtocolVersionEndsTheSession(t *testing.T) {
	var logins int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn := must(websocket.Accept(w, r, nil))
		logins++
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(
			`{"type":"VersionMismatch","data":{"server_version":"2.0.0"}}`))
		_, _, _ = conn.Read(r.Context())
	}))
	defer server.Close()
	signer := must(NewSigner(solana.NewWallet().PrivateKey))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	session := must(Connect(ctx, Config{
		URL: server.URL, Signer: signer, MakerOwner: signer.PublicKey(),
	}))
	equal(t, "code", ended(t, session), "version_mismatch")
	equal(t, "logins", logins, 1)
}

// push makes the venue send one frame and then answer.
func push(kind string, data map[string]any) *venue {
	return &venue{onMessage: func(
		reply func(string, map[string]any), _ *websocket.Conn, m message,
	) {
		if m.Type == "Push" {
			reply(kind, data)
			reply("Reply", map[string]any{
				"request_id": m.Data["request_id"], "result": map[string]any{"type": "done"},
			})
		}
	}}
}

func TestTheVenueControlsALiveSession(t *testing.T) {
	generic := func(code string) map[string]any {
		return map[string]any{
			"type": "Generic", "data": map[string]any{"code": code, "message": "x"},
		}
	}
	t.Run("replaced", func(t *testing.T) {
		session, ctx := start(t, push("Error", generic("session_replaced")), 0)
		until[Ready](t, session)
		_, _ = session.Request(ctx, "Push", nil)
		equal(t, "code", ended(t, session), "session_replaced")
	})
	t.Run("expired", func(t *testing.T) {
		session, ctx := start(t, push("Error", generic("session_expired")), 0)
		until[Ready](t, session)
		_, _ = session.Request(ctx, "Push", nil)
		ready, _ := until[Ready](t, session)
		equal(t, "epoch", ready.Epoch, uint64(2))
	})
	t.Run("challenged again", func(t *testing.T) {
		v := push("AuthRequest", map[string]any{"challenge": testChallenge})
		session, ctx := start(t, v, 0)
		until[Ready](t, session)
		must(session.Request(ctx, "Push", nil))
		must(RequestAll[json.RawMessage](ctx, session, "GetTokens", "tokens", nil))
		equal(t, "answers", len(v.sent("AuthChallenge")), 2)
		_, live := session.Epoch()
		equal(t, "live", live, true)
	})
}

// failingSigner fails its first signature, as a remote signer may.
type failingSigner struct {
	Signer
	failed bool
}

func (s *failingSigner) Sign(ctx context.Context, message []byte) (solana.Signature, error) {
	if !s.failed {
		s.failed = true
		return solana.Signature{}, errors.New("signer timeout")
	}
	return s.Signer.Sign(ctx, message)
}

func TestASignerFailureAtLoginIsRetried(t *testing.T) {
	t.Parallel()
	signer := &failingSigner{Signer: must(NewSigner(solana.NewWallet().PrivateKey))}
	session, _ := startRole(t, &venue{}, Config{
		Role: VaultOperator, Vault: key(5), Signer: signer,
	})
	until[Disconnected](t, session)
	until[Ready](t, session)
}

func TestALoginClearsBadSignatures(t *testing.T) {
	t.Parallel()
	v := &venue{authError: "invalid_signature"}
	session, _ := start(t, v, 0)
	until[Disconnected](t, session)
	until[Disconnected](t, session)
	v.setAuthError("")
	until[Ready](t, session)
	equal(t, "bad signatures", session.badSignatures, 0)
}

func TestOtherLoginErrorsAreRetried(t *testing.T) {
	v := &venue{authError: "temporary"}
	session, _ := start(t, v, 0)
	until[Disconnected](t, session)
	v.setAuthError("")
	ready, _ := until[Ready](t, session)
	equal(t, "epoch", ready.Epoch, uint64(1))
}

func TestASlowReaderGetsAGap(t *testing.T) {
	v := &venue{onMessage: func(reply func(string, map[string]any), _ *websocket.Conn, m message) {
		for range 50 {
			reply("StatsUpdate", nil)
		}
		reply("Last", nil)
		reply("Reply", map[string]any{
			"request_id": m.Data["request_id"], "result": map[string]any{"type": "done"},
		})
	}}
	session, ctx := start(t, v, 20)
	until[Ready](t, session)
	must(session.Request(ctx, "Flood", nil))
	until[Gap](t, session)
	for event := range session.Events() {
		if frame, ok := event.(Frame); ok && frame.Type == "Last" {
			return
		}
	}
	t.Fatal("the newest frame was lost")
}

func TestAnOverflowKeepsTheNewestState(t *testing.T) {
	session := &Session{events: make(chan Event, minBuffer)}
	for _, event := range []Event{Ready{1}, Disconnected{}, Ready{2}, Frame{Type: "Last"}} {
		session.publish(event)
	}
	close(session.events)
	var events []Event
	for event := range session.events {
		events = append(events, event)
	}
	equal(t, "events", events, []Event{Gap{}, Ready{2}, Frame{Type: "Last"}})
}

func TestARequestKeepsItsID(t *testing.T) {
	v := &venue{onMessage: func(reply func(string, map[string]any), _ *websocket.Conn, m message) {
		if m.Type == "SwapQuote" {
			reply("Reply", map[string]any{"request_id": m.Data["request_id"], "result": map[string]any{
				"type": "swap_quote", "request_id": m.Data["request_id"],
			}})
		}
	}}
	session, ctx := start(t, v, 0)
	until[Ready](t, session)
	swap := NewSwapRequest(key(5), SecondToMain, 1, 50)
	frame := must(session.Request(ctx, "SwapQuote", swap.Data()))
	var answer struct{ Result SwapQuote }
	if err := frame.Decode(&answer); err != nil {
		t.Fatal(err)
	}
	equal(t, "quote", answer.Result.RequestID, swap.ID)
	must(session.Request(ctx, "SwapQuote", map[string]any{"request_id": ""}))
	equal(t, "made", len(v.sent("SwapQuote")[1]["request_id"].(string)), 36)

	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	first := make(chan error)
	silent := map[string]any{"request_id": "mine"}
	go func() {
		_, err := session.Request(short, "Silent", silent)
		first <- err
	}()
	for len(v.sent("Silent")) == 0 {
		time.Sleep(time.Millisecond)
	}
	if _, err := session.Request(ctx, "Silent", silent); err == nil || errors.Is(err, ErrUnknownOutcome) {
		t.Errorf("a second request with a pending id: %v", err)
	}
	if err := <-first; !errors.Is(err, ErrUnknownOutcome) {
		t.Error(err)
	}
	equal(t, "sent", len(v.sent("Silent")), 1)
}

func TestACancelledCallerDoesNotCloseTheSession(t *testing.T) {
	session, ctx := start(t, &venue{}, 0)
	until[Ready](t, session)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for range 40 {
		_, asked := session.Request(cancelled, "CancelQuote", nil)
		for _, err := range []error{session.Quote(cancelled, &Quote{}, 1), asked} {
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnknownOutcome) {
				t.Fatal(err)
			}
		}
	}
	must(RequestAll[json.RawMessage](ctx, session, "GetTokens", "tokens", nil))
	epoch, live := session.Epoch()
	equal(t, "epoch", []any{epoch, live}, []any{uint64(1), true})
}

func TestAFailedWriteHasAnUnknownOutcome(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = must(websocket.Accept(w, r, nil))
	}))
	defer server.Close()
	ctx := t.Context()
	conn, _, err := websocket.Dial(ctx, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The venue never reads, so the write that fills the socket has to time out.
	for err == nil {
		err = send(ctx, conn, "Fill", strings.Repeat("a", 30_000))
	}
	if !errors.Is(err, ErrUnknownOutcome) || !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	if err := send(ctx, conn, "Quote", nil); !errors.Is(err, ErrUnknownOutcome) {
		t.Error("the socket is still open:", err)
	}
}

func TestOversizedMessagesAreRefusedLocally(t *testing.T) {
	v := &venue{}
	session, ctx := start(t, v, 0)
	until[Ready](t, session)
	big := strings.Repeat("a", maxMessageBytes)
	_, tooLong := session.Request(ctx, "Big", map[string]any{"text": big})
	for _, err := range []error{
		session.BatchQuotes(ctx, make([]*Quote, 51), 1),
		session.Quote(ctx, &Quote{RfqID: big}, 1),
		tooLong,
	} {
		if err == nil || errors.Is(err, ErrUnknownOutcome) {
			t.Error(err)
		}
	}
	if err := session.BatchQuotes(ctx, make([]*Quote, 50), 1); err != nil {
		t.Error(err)
	}
	must(RequestAll[json.RawMessage](ctx, session, "GetTokens", "tokens", nil))
	equal(t, "sent", []int{len(v.sent("BatchQuotes")), len(v.sent("Quote")), len(v.sent("Big"))},
		[]int{1, 0, 0})
}

func TestRfqCreatedIsAlsoAnEvent(t *testing.T) {
	v := &venue{onMessage: func(reply func(string, map[string]any), _ *websocket.Conn, m message) {
		reply("RfqCreated", m.Data)
	}}
	session, ctx := start(t, v, 0)
	until[Ready](t, session)
	frame := must(session.Request(ctx, "RfqRequest", nil))
	equal(t, "answer", frame.Type, "RfqCreated")
	event, _ := until[Frame](t, session)
	equal(t, "event", event, frame)
}

func drop(m message, conn *websocket.Conn) {
	if m.Type == "Drop" {
		_ = conn.CloseNow()
	}
}

func TestSubscriptionChangesSurviveAReconnect(t *testing.T) {
	t.Parallel()
	v := &venue{onMessage: func(_ func(string, map[string]any), conn *websocket.Conn, m message) {
		drop(m, conn)
	}}
	session, ctx := startRole(t, v, Config{UnderlyingMints: []solana.PublicKey{key(1)}})
	until[Ready](t, session)
	change := func(kind string, data map[string]any) {
		t.Helper()
		if _, err := session.Request(ctx, kind, data); err != nil {
			t.Fatal(kind, err)
		}
	}
	mints := func(seeds ...byte) (out []solana.PublicKey) {
		for _, seed := range seeds {
			out = append(out, key(seed))
		}
		return out
	}
	reconnect := func() map[string]any {
		_, _ = session.Request(ctx, "Drop", nil)
		until[Ready](t, session)
		sent := v.sent("Subscribe")
		return sent[len(sent)-1]
	}
	change("AddMints", map[string]any{"underlying_mints": mints(1, 2, 3), "quote_mints": mints(4)})
	change("RemoveMints", map[string]any{"underlying_mints": mints(1), "quote_mints": mints()})
	change("AddChannels", map[string]any{"channels": []string{"trades", "rfqs", "stats"}})
	change("RemoveChannels", map[string]any{"channels": []string{"stats"}})
	v.mu.Lock()
	v.refused = map[string]map[string]any{"AddMints": {"type": "InternalError"}}
	v.mu.Unlock()
	if _, err := session.Request(ctx, "AddMints", map[string]any{
		"underlying_mints": mints(9),
	}); err == nil {
		t.Error("the venue accepted a refused change")
	}
	scope := func(seeds ...byte) map[string]any {
		only := []any{}
		for _, seed := range seeds {
			only = append(only, key(seed).String())
		}
		return map[string]any{"type": "only", "mints": only}
	}
	got := reconnect()
	equal(t, "mints", []any{got["underlying_mints"], got["quote_mints"]},
		[]any{scope(2, 3), map[string]any{"type": "all"}})
	equal(t, "channels", got["channels"], []any{"rfqs", "trades"})

	change("Subscribe", map[string]any{
		"shapes": PhysicalShapes, "channels": []string{"stats"},
		"underlying_mints": map[string]any{"type": "all"},
		"quote_mints":      map[string]any{"type": "only", "mints": mints(5)},
	})
	change("Unsubscribe", map[string]any{"channels": []string{"rfqs", "trades"}})
	change("RemoveMints", map[string]any{"underlying_mints": mints(), "quote_mints": mints(5)})
	got = reconnect()
	delete(got, "request_id")
	equal(t, "subscribed", got, map[string]any{
		"shapes": map[string]any{
			"physical_single": true, "collar": false, "cash": map[string]any{"type": "none"},
		},
		"channels":         []any{"stats"},
		"underlying_mints": map[string]any{"type": "all"},
		"quote_mints":      scope(),
	})
}

func TestAVaultStaysUnsubscribed(t *testing.T) {
	t.Parallel()
	v := &venue{onMessage: func(_ func(string, map[string]any), conn *websocket.Conn, m message) {
		drop(m, conn)
	}}
	session, ctx := startRole(t, v, Config{Role: VaultOperator, Vault: key(5)})
	until[Ready](t, session)
	must(session.Request(ctx, "Unsubscribe", map[string]any{"channels": []string{"vaults"}}))
	_, _ = session.Request(ctx, "Drop", nil)
	until[Ready](t, session)
	equal(t, "requests", []int{len(v.sent("Subscribe")), len(v.sent("Unsubscribe"))}, []int{1, 2})
}

func TestMakerDataReadsItsSummaryOnEachConnect(t *testing.T) {
	t.Parallel()
	v := &venue{onMessage: func(_ func(string, map[string]any), conn *websocket.Conn, m message) {
		drop(m, conn)
	}}
	session, ctx := startRole(t, v, Config{Role: MakerData})
	_, frames := until[Ready](t, session)
	login := []string{"Welcome", "AuthRequest", "AuthSuccess", "MmSummary"}
	equal(t, "frames", frames, login)
	v.mu.Lock()
	v.paged = true
	v.mu.Unlock()
	_, _ = session.Request(ctx, "Drop", nil)
	_, frames = until[Ready](t, session)
	equal(t, "paged", frames, append(login, "MakerPositions", "MyCaps", "MakerMarkets",
		"MyQuotes", "QuoteUpdate", "Tokens", "Tokens"))
	equal(t, "status", v.sent("GetMakerPositions")[0]["status"],
		map[string]any{"type": "only", "value": []any{"open", "funded"}})
}

func TestAGovernanceThatCannotQuoteBecomesReady(t *testing.T) {
	refusal := map[string]any{
		"type": "Unauthenticated", "data": map[string]any{"action": "read_maker_data"},
	}
	reads := map[string]map[string]any{
		"GetMmSummary": refusal, "GetActiveRfqs": refusal, "GetMyQuotes": refusal,
	}
	session, _ := startRole(t, &venue{refused: reads}, Config{Role: VaultOperator, Vault: key(5)})
	_, frames := until[Ready](t, session)
	equal(t, "frames", frames, []string{
		"Welcome", "AuthRequest", "VaultAuthSuccess", "MyActiveRfqs", "Positions", "Tokens", "Tokens",
	})
	maker, _ := start(t, &venue{refused: reads}, 0)
	until[Disconnected](t, maker)
}

func TestErrorActions(t *testing.T) {
	var table struct {
		Codes map[string]ErrorAction
		Typed []struct {
			Error  json.RawMessage
			Action ErrorAction
		}
	}
	load(t, "error_actions.json", &table)
	check := func(detail any, delivery string, want ErrorAction) {
		t.Helper()
		var refused *RequestError
		err := refusal(Frame{"Reply", must(json.Marshal(map[string]any{"result": map[string]any{
			"type": "error", "delivery": delivery, "error": detail,
		}}))})
		if !errors.As(err, &refused) {
			t.Fatal(err)
		}
		equal(t, refused.Error(), refused.Action(), want)
		equal(t, "unknown outcome", errors.Is(err, ErrUnknownOutcome), delivery == "unknown")
	}
	generic := func(code string) any {
		return map[string]any{"type": "Generic", "data": map[string]any{"code": code, "message": "x"}}
	}
	for code, action := range table.Codes {
		check(generic(code), "not_applicable", action)
	}
	for _, typed := range table.Typed {
		check(typed.Error, "not_forwarded", typed.Action)
	}
	check(generic("trading_paused"), "unknown", ActionReconcile)
	check(generic("added_later"), "not_forwarded", ActionStop)
}

func TestConnectRefusesAnUnusableConfig(t *testing.T) {
	signer := must(NewSigner(solana.NewWallet().PrivateKey))
	good := Config{URL: "wss://venue", Signer: signer, MakerOwner: signer.PublicKey()}
	vault := good
	vault.Role, vault.Vault = VaultOperator, key(5)
	for name, change := range map[string]func() Config{
		"empty url": func() Config { c := good; c.URL = " "; return c },
		"no scheme": func() Config { c := good; c.URL = "venue/maker"; return c },
		"ftp":       func() Config { c := good; c.URL = "ftp://venue"; return c },
		"no host":   func() Config { c := good; c.URL = "wss://"; return c },
		"cash type": func() Config { c := good; c.Shapes = &Shapes{Cash: CashShapes{Type: "all"}}; return c },
		"no limits": func() Config { c := good; c.Shapes = &Shapes{Cash: CashShapes{Type: "legs"}}; return c },
		"five legs": func() Config {
			c := good
			c.Shapes = &Shapes{Cash: CashShapes{"legs", 1, 5, 1}}
			return c
		},
		"vault underlying mints": func() Config {
			c := vault
			c.UnderlyingMints = []solana.PublicKey{key(1)}
			return c
		},
		"vault quote mints": func() Config { c := vault; c.QuoteMints = []solana.PublicKey{key(1)}; return c },
	} {
		if _, err := Connect(t.Context(), change()); err == nil {
			t.Error("accepted", name)
		}
	}
}

func TestSentMessagesMatchTheWire(t *testing.T) {
	var frames map[string]message
	load(t, "structures_wire.json", &frames)
	var pages []message
	load(t, "paging_wire.json", &pages)
	for _, page := range pages {
		frames[page.Type] = page
	}
	raw := func(kind string) []byte { return must(json.Marshal(frames[kind].Data)) }
	var filter struct {
		Shapes          Shapes    `json:"shapes"`
		UnderlyingMints MintScope `json:"underlying_mints"`
		QuoteMints      MintScope `json:"quote_mints"`
	}
	var quote, replacement Quote
	for kind, into := range map[string]any{
		"Subscribe": &filter, "Quote": &quote, "ReplaceQuote": &replacement,
	} {
		if err := json.Unmarshal(raw(kind), into); err != nil {
			t.Fatal(err)
		}
	}
	v := &venue{onMessage: func(reply func(string, map[string]any), _ *websocket.Conn, m message) {
		if strings.HasPrefix(m.Type, "Cancel") {
			reply("Reply", map[string]any{
				"request_id": m.Data["request_id"], "result": map[string]any{"type": "accepted"},
			})
		}
	}}
	session, ctx := startRole(t, v, Config{
		Shapes: &filter.Shapes, UnderlyingMints: filter.UnderlyingMints.Mints,
		QuoteMints: filter.QuoteMints.Mints, KeepQuotesOnDisconnect: true, ClientName: "bot",
	})
	until[Ready](t, session)
	market := key(7)
	for _, err := range []error{
		session.Quote(ctx, &quote, 1),
		session.ReplaceQuote(ctx, &replacement, quote.OrderID, 1),
		session.BatchQuotes(ctx, []*Quote{&quote}, 1),
		session.SendIndicativePrices(ctx, IndicativePricesResponse{
			RequestID: "asked", MarketPDA: market, Kind: Call, Side: "buy",
		}, 1),
		session.CancelQuote(ctx, "rfq"),
		session.CancelAllQuotes(ctx, &market),
		session.CancelAllQuotes(ctx, nil),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	data := &venue{paged: true}
	reader, _ := startRole(t, data, Config{Role: MakerData, ClientVersion: "2"})
	until[Ready](t, reader)
	operator := &venue{}
	vault, _ := startRole(t, operator, Config{Role: VaultOperator, Vault: key(5)})
	until[Ready](t, vault)

	same := func(kind string, got, want map[string]any) {
		t.Helper()
		if _, asked := want["request_id"]; asked {
			got["request_id"] = want["request_id"]
		}
		equal(t, kind, got, want)
	}
	for _, kind := range []string{"Subscribe", "Quote", "ReplaceQuote"} {
		same(kind, v.sent(kind)[0], frames[kind].Data)
	}
	page := func(from *venue, kind string, changes map[string]any) {
		t.Helper()
		want := frames[kind].Data
		want["limit"] = 200.0
		for name, value := range changes {
			want[name] = value
		}
		same(kind, from.sent(kind)[0], want)
	}
	status := map[string]any{
		"status": map[string]any{"type": "only", "value": []any{"open", "funded"}},
	}
	page(v, "GetSubscriptions", nil)
	page(v, "GetActiveRfqs", nil)
	page(v, "GetMyQuotes", nil)
	page(v, "GetTokens", nil)
	page(data, "GetMmSummary", nil)
	page(data, "GetMakerPositions", status)
	page(data, "GetMyCaps", nil)
	page(data, "GetMarketsForMaker", nil)
	page(operator, "GetPositions", status)
	page(operator, "GetMyActiveRfqs", nil)

	for kind, want := range map[string]map[string]any{
		"BatchQuotes": {"quotes": []any{frames["Quote"].Data}},
		"IndicativePricesResponse": {
			"request_id": "asked", "market_pda": market.String(), "kind": "call", "side": "buy",
			"prices": []any{},
		},
		"CancelQuote": {"request_id": nil, "rfq_id": "rfq"},
		"CancelAllQuotes": {
			"request_id": nil, "market_pda": map[string]any{"type": "only", "value": market.String()},
		},
		"Hello": {
			"protocol_version": "1.0.0", "on_disconnect": "keep_quotes",
			"client_name": "bot", "client_version": "0.1.0",
		},
	} {
		same(kind, v.sent(kind)[0], want)
	}
	same("CancelAllQuotes", v.sent("CancelAllQuotes")[1], map[string]any{
		"request_id": nil, "market_pda": map[string]any{"type": "all"},
	})
	same("Hello", data.sent("Hello")[0], map[string]any{
		"protocol_version": "1.0.0", "on_disconnect": "cancel_quotes",
		"client_name": "acta-go", "client_version": "2",
	})
}

func TestAPingFindsADeadConnection(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	v := &venue{onMessage: func(func(string, map[string]any), *websocket.Conn, message) { <-release }}
	session, ctx := startRole(t, v, Config{
		PingInterval: 20 * time.Millisecond, PingTimeout: 100 * time.Millisecond,
	})
	until[Ready](t, session)
	started := time.Now()
	_, _ = session.Request(ctx, "Silent", nil)
	if waited := time.Since(started); waited > 2*time.Second {
		t.Error("the session noticed after", waited)
	}
}
