package adcashevidence

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var (
	testScope = Scope{
		TenantID: "tenant-a", CountryCode: "IN", Provider: "ADMOB",
		PublisherID: "pub-123", SettlementAccountID: "settlement-alias-a",
	}
	testRemittance = AuthorityConfig{ID: "publisher-remittances", Key: bytes.Repeat([]byte{0xA1}, 32)}
	testBank       = AuthorityConfig{ID: "bank-credits", Key: bytes.Repeat([]byte{0xB2}, 32)}
	testFinalized  = time.Date(2025, 11, 20, 8, 15, 0, 0, time.UTC)
	testSettled    = testFinalized.Add(time.Hour)
)

func validRemittance(request wireRequest) wireResponse[remittanceClaims] {
	return wireResponse[remittanceClaims]{
		Status: remittanceFinal, ObservedAt: time.Now(),
		Receipt: remittanceClaims{
			commonClaims: commonClaims{
				Scope: request.Scope, AuthorityID: testRemittance.ID, Reference: request.Reference,
				Currency: "INR", AmountMinor: 195032,
			},
			FinalizedAt: testFinalized,
		},
	}
}

func validBankMovement(request wireRequest) wireResponse[bankMovementClaims] {
	return wireResponse[bankMovementClaims]{
		Status: bankCredit, ObservedAt: time.Now(),
		Receipt: bankMovementClaims{
			commonClaims: commonClaims{
				Scope: request.Scope, AuthorityID: testBank.ID, Reference: request.Reference,
				Currency: "INR", AmountMinor: 195032,
			},
			RemittanceAuthorityID: testRemittance.ID, RemittanceReference: "remittance-204",
			SettledAt: testSettled,
		},
	}
}

func marshal[T any](v T) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func checkedHandler(t *testing.T, authority AuthorityConfig, path string,
	handle func(http.ResponseWriter, *http.Request, wireRequest, string)) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		proof := r.Header.Get(signatureHeader)
		var request wireRequest
		if err != nil || r.Method != http.MethodPost || r.URL.Path != path || r.URL.RawQuery != "" ||
			r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Cache-Control") != "no-store" ||
			proof != requestProof(endpoint{url: &url.URL{Path: path}, id: authority.ID, key: authority.Key}, body) ||
			!decode(body, &request) {
			t.Error("invalid advertising cash lookup protocol")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		nonce, err := hex.DecodeString(request.Nonce)
		now := time.Now().UnixMilli()
		if err != nil || len(nonce) != 16 || request.Scope != testScope || request.AuthorityID != authority.ID ||
			request.Issued > now || request.Deadline <= now || request.Deadline-request.Issued != lifetime.Milliseconds() {
			t.Error("invalid advertising cash lookup scope or timing")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		handle(w, r, request, proof)
	})
}

func signedReply(w http.ResponseWriter, key []byte, request string, status int, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(signatureHeader, responseProof(key, request, status, raw))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func newTestClient(t *testing.T, remittance, bank http.Handler) *Client {
	t.Helper()
	if remittance == nil {
		remittance = http.NotFoundHandler()
	}
	if bank == nil {
		bank = http.NotFoundHandler()
	}
	r, b := httptest.NewServer(remittance), httptest.NewServer(bank)
	t.Cleanup(r.Close)
	t.Cleanup(b.Close)
	rc, bc := testRemittance, testBank
	rc.BaseURL, bc.BaseURL = r.URL, b.URL
	c, err := NewClient(rc, bc, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func TestIndependentExactReceiptLookups(t *testing.T) {
	var remittanceCalls, bankCalls atomic.Int32
	c := newTestClient(t, checkedHandler(t, testRemittance, remittancePath,
		func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
			reply := validRemittance(request)
			switch remittanceCalls.Add(1) {
			case 2:
				reply.Receipt.FinalizedAt = testFinalized.In(time.FixedZone("IST", 5*60*60+30*60))
			case 3:
				reply.Receipt.AmountMinor++
			}
			signedReply(w, testRemittance.Key, proof, http.StatusOK, marshal(reply))
		}), checkedHandler(t, testBank, bankMovementPath,
		func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
			bankCalls.Add(1)
			signedReply(w, testBank.Key, proof, http.StatusOK, marshal(validBankMovement(request)))
		}))
	if remittanceCalls.Load() != 0 || bankCalls.Load() != 0 {
		t.Fatal("constructor contacted an authority")
	}
	remittanceLookup := Lookup{Scope: testScope, Reference: "remittance-204"}
	remittance, err := c.ReadRemittance(t.Context(), remittanceLookup)
	if err != nil || !remittance.ValidFor(remittanceLookup) || remittance.AmountMinor != 195032 ||
		remittance.AuthorityID != testRemittance.ID || remittance.Currency != "INR" || remittance.FinalizedAt != testFinalized {
		t.Fatalf("invalid remittance %+v, error %v", remittance, err)
	}
	repeated, err := c.ReadRemittance(t.Context(), remittanceLookup)
	if err != nil || repeated.EvidenceSHA256 != remittance.EvidenceSHA256 || repeated.FinalizedAt != remittance.FinalizedAt {
		t.Fatalf("repeated read changed evidence identity %+v, error %v", repeated, err)
	}
	changed, err := c.ReadRemittance(t.Context(), remittanceLookup)
	if err != nil || changed.EvidenceSHA256 == remittance.EvidenceSHA256 || changed.AmountMinor != remittance.AmountMinor+1 {
		t.Fatalf("changed source evidence reused original fingerprint %+v, error %v", changed, err)
	}
	bankLookup := Lookup{Scope: testScope, Reference: "credit-503"}
	bank, err := c.ReadBankMovement(t.Context(), bankLookup)
	if err != nil || !bank.ValidFor(bankLookup) || bank.AmountMinor != remittance.AmountMinor ||
		bank.Currency != remittance.Currency || bank.AuthorityID != testBank.ID ||
		bank.RemittanceAuthorityID != remittance.AuthorityID || bank.RemittanceReference != remittance.Reference ||
		bank.SettledAt != testSettled || bank.EvidenceSHA256 == remittance.EvidenceSHA256 ||
		remittanceCalls.Load() != 3 || bankCalls.Load() != 1 {
		t.Fatalf("invalid bank movement %+v, error %v", bank, err)
	}
}

func TestRejectsUnverifiableRemittances(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*wireResponse[remittanceClaims])
	}{
		{"wrong tenant", func(r *wireResponse[remittanceClaims]) { r.Receipt.Scope.TenantID = "tenant-b" }},
		{"wrong country", func(r *wireResponse[remittanceClaims]) { r.Receipt.Scope.CountryCode = "GB" }},
		{"wrong publisher", func(r *wireResponse[remittanceClaims]) { r.Receipt.Scope.PublisherID = "pub-321" }},
		{"wrong account", func(r *wireResponse[remittanceClaims]) { r.Receipt.Scope.SettlementAccountID = "settlement-alias-b" }},
		{"wrong reference", func(r *wireResponse[remittanceClaims]) { r.Receipt.Reference = "remittance-205" }},
		{"wrong authority", func(r *wireResponse[remittanceClaims]) { r.Receipt.AuthorityID = testBank.ID }},
		{"estimated earnings", func(r *wireResponse[remittanceClaims]) { r.Status = "ESTIMATED" }},
		{"finalized earnings", func(r *wireResponse[remittanceClaims]) { r.Status = "FINALIZED_EARNINGS" }},
		{"negative", func(r *wireResponse[remittanceClaims]) { r.Receipt.AmountMinor = -100 }},
		{"zero", func(r *wireResponse[remittanceClaims]) { r.Receipt.AmountMinor = 0 }},
		{"invalid currency", func(r *wireResponse[remittanceClaims]) { r.Receipt.Currency = "inr" }},
		{"stale observation", func(r *wireResponse[remittanceClaims]) { r.ObservedAt = time.Now().Add(-5 * time.Second) }},
		{"future observation", func(r *wireResponse[remittanceClaims]) { r.ObservedAt = time.Now().Add(5 * time.Second) }},
		{"future receipt", func(r *wireResponse[remittanceClaims]) { r.Receipt.FinalizedAt = r.ObservedAt.Add(time.Second) }},
		{"missing finality date", func(r *wireResponse[remittanceClaims]) { r.Receipt.FinalizedAt = time.Time{} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newTestClient(t, checkedHandler(t, testRemittance, remittancePath,
				func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
					reply := validRemittance(request)
					test.change(&reply)
					signedReply(w, testRemittance.Key, proof, http.StatusOK, marshal(reply))
				}), nil)
			if value, err := c.ReadRemittance(t.Context(), Lookup{Scope: testScope, Reference: "remittance-204"}); value != (Remittance{}) || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("accepted unverifiable evidence %+v, error %v", value, err)
			}
		})
	}
}

func TestRejectsUnverifiableBankMovements(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*wireResponse[bankMovementClaims])
	}{
		{"settled debit", func(r *wireResponse[bankMovementClaims]) { r.Status = "SETTLED_DEBIT" }},
		{"pending credit", func(r *wireResponse[bankMovementClaims]) { r.Status = "PENDING_CREDIT" }},
		{"missing remittance link", func(r *wireResponse[bankMovementClaims]) { r.Receipt.RemittanceReference = "" }},
		{"wrong remittance issuer", func(r *wireResponse[bankMovementClaims]) { r.Receipt.RemittanceAuthorityID = "other-remittances" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newTestClient(t, nil, checkedHandler(t, testBank, bankMovementPath,
				func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
					reply := validBankMovement(request)
					test.change(&reply)
					signedReply(w, testBank.Key, proof, http.StatusOK, marshal(reply))
				}))
			if value, err := c.ReadBankMovement(t.Context(), Lookup{Scope: testScope, Reference: "credit-503"}); value != (BankMovement{}) || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("accepted unverifiable evidence %+v, error %v", value, err)
			}
		})
	}
}

func TestRejectsTamperingReplayAndUnboundedBodies(t *testing.T) {
	for _, test := range []struct {
		name  string
		reply func(w http.ResponseWriter, proof string, raw []byte)
	}{
		{"different key", func(w http.ResponseWriter, proof string, raw []byte) {
			signedReply(w, testBank.Key, proof, http.StatusOK, raw)
		}},
		{"tampered status", func(w http.ResponseWriter, proof string, raw []byte) {
			w.Header().Set(signatureHeader, responseProof(testRemittance.Key, proof, http.StatusNotFound, raw))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
		}},
		{"tampered body", func(w http.ResponseWriter, proof string, raw []byte) {
			w.Header().Set(signatureHeader, responseProof(testRemittance.Key, proof, http.StatusOK, raw))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(append(raw, ' '))
		}},
		{"duplicate proof", func(w http.ResponseWriter, proof string, raw []byte) {
			proof = responseProof(testRemittance.Key, proof, http.StatusOK, raw)
			w.Header().Set(signatureHeader, proof)
			w.Header().Add(signatureHeader, proof)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		}},
		{"unknown field", func(w http.ResponseWriter, proof string, raw []byte) {
			signedReply(w, testRemittance.Key, proof, http.StatusOK, append(raw[:len(raw)-1], []byte(`,"account_number":"sample"}`)...))
		}},
		{"trailing JSON", func(w http.ResponseWriter, proof string, raw []byte) {
			signedReply(w, testRemittance.Key, proof, http.StatusOK, append(raw, []byte("{}")...))
		}},
		{"oversized signed response", func(w http.ResponseWriter, proof string, raw []byte) {
			signedReply(w, testRemittance.Key, proof, http.StatusOK, append(raw, bytes.Repeat([]byte(" "), maxBody)...))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newTestClient(t, checkedHandler(t, testRemittance, remittancePath,
				func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
					test.reply(w, proof, marshal(validRemittance(request)))
				}), nil)
			if value, err := c.ReadRemittance(t.Context(), Lookup{Scope: testScope, Reference: "remittance-204"}); value != (Remittance{}) || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("accepted invalid response %+v, error %v", value, err)
			}
		})
	}
}

func TestCapturedResponseCannotReplay(t *testing.T) {
	type capturedResponse struct {
		proof string
		body  []byte
	}
	var captured atomic.Pointer[capturedResponse]
	c := newTestClient(t, checkedHandler(t, testRemittance, remittancePath,
		func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
			original := captured.Load()
			if original == nil {
				original = &capturedResponse{proof: proof, body: marshal(validRemittance(request))}
				captured.Store(original)
			}
			signedReply(w, testRemittance.Key, original.proof, http.StatusOK, original.body)
		}), nil)
	lookup := Lookup{Scope: testScope, Reference: "remittance-204"}
	if _, err := c.ReadRemittance(t.Context(), lookup); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadRemittance(t.Context(), lookup); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("captured response replay returned %v", err)
	}
}

func TestProofInteroperability(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	authority := endpoint{url: &url.URL{Path: remittancePath}, id: testRemittance.ID, key: key}
	proof := requestProof(authority, []byte(`{"reference":"remittance-204"}`))
	if proof != "5c9459f89d991780aa2da664f12a8a60b1a7b693d9b241337ea8be487c7f94cc" {
		t.Fatalf("request proof %q differs from independent HMAC vector", proof)
	}
	proof = responseProof(key, proof, http.StatusNotFound, nil)
	if proof != "6ec721cd10b3627b9298af4d9f3bcae5625e8e200b368d78331a944cbfff21de" {
		t.Fatalf("response proof %q differs from independent HMAC vector", proof)
	}
}

func TestAuthenticatedErrorsAndOutage(t *testing.T) {
	for _, test := range []struct {
		status int
		signed bool
		want   error
	}{
		{http.StatusNotFound, true, ErrNotFound},
		{http.StatusForbidden, true, ErrDenied},
		{http.StatusNotFound, false, ErrUnavailable},
		{http.StatusForbidden, false, ErrUnavailable},
		{http.StatusServiceUnavailable, true, ErrUnavailable},
	} {
		c := newTestClient(t, checkedHandler(t, testRemittance, remittancePath,
			func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
				if test.signed {
					signedReply(w, testRemittance.Key, proof, test.status, nil)
					return
				}
				w.WriteHeader(test.status)
			}), nil)
		if value, err := c.ReadRemittance(t.Context(), Lookup{Scope: testScope, Reference: "remittance-204"}); value != (Remittance{}) || !errors.Is(err, test.want) {
			t.Fatalf("status %d signed %v: got %+v, error %v, want %v", test.status, test.signed, value, err, test.want)
		}
	}
}

func TestRejectsRedirectAndHonorsDeadline(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
	}))
	defer target.Close()
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}), checkedHandler(t, testBank, bankMovementPath, func(w http.ResponseWriter, r *http.Request, request wireRequest, proof string) {
		<-r.Context().Done()
	}))
	if _, err := c.ReadRemittance(t.Context(), Lookup{Scope: testScope, Reference: "remittance-204"}); !errors.Is(err, ErrUnavailable) || redirected.Load() {
		t.Fatalf("redirect was followed or accepted, error %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.ReadBankMovement(ctx, Lookup{Scope: testScope, Reference: "credit-503"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("timed out lookup returned %v", err)
	}
}

func TestConfigurationAndLookupRejectInvalidInput(t *testing.T) {
	r, b := testRemittance, testBank
	r.BaseURL, b.BaseURL = "https://remittance.example.test", "https://bank.example.test"
	for _, invalid := range []string{"https://:443", "https://remote.test?", "https://remote.test#", "https://remote.test/path",
		"https://secret@remote.test", "https://tést.example.test", "http://remote.test", "ftp://localhost"} {
		changed := r
		changed.BaseURL = invalid
		if _, err := NewClient(changed, b, true); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid base URL %q", invalid)
		}
	}
	for _, changed := range []AuthorityConfig{
		{BaseURL: "http://localhost", ID: b.ID, Key: b.Key},
		{BaseURL: r.BaseURL, ID: b.ID, Key: r.Key},
		{BaseURL: r.BaseURL, ID: r.ID, Key: b.Key},
		{BaseURL: r.BaseURL, ID: " invalid", Key: r.Key},
		{BaseURL: r.BaseURL, ID: r.ID, Key: r.Key[:16]},
	} {
		if _, err := NewClient(changed, b, false); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid configuration with URL %q and authority %q", changed.BaseURL, changed.ID)
		}
	}
	c, err := NewClient(r, b, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseIdleConnections()
	for _, value := range []string{"", " credit-503", "credit/503", "credit-503\n", strings.Repeat("a", 129)} {
		if _, err := c.ReadBankMovement(t.Context(), Lookup{Scope: testScope, Reference: value}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid lookup %q, error %v", value, err)
		}
	}
	if _, err := c.ReadRemittance(t.Context(), Lookup{Scope: Scope{CountryCode: "IN"}, Reference: "remittance-204"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted unscoped lookup, error %v", err)
	}
}

func TestProductionAuthoritiesRequireDistinctHostnames(t *testing.T) {
	for _, urls := range [][2]string{
		{"https://receipts.example.test", "https://receipts.example.test"},
		{"https://receipts.example.test", "https://RECEIPTS.example.test.:8443"},
		{"https://[2001:db8::1]", "https://[2001:0db8:0000:0000:0000:0000:0000:0001]:443"},
		{"https://127.0.0.1", "https://[::ffff:127.0.0.1]"},
	} {
		r, b := testRemittance, testBank
		r.BaseURL, b.BaseURL = urls[0], urls[1]
		if _, err := NewClient(r, b, false); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted shared production hostname for %q and %q", r.BaseURL, b.BaseURL)
		}
	}
	r, b := testRemittance, testBank
	r.BaseURL, b.BaseURL = "http://127.0.0.1:17401", "http://127.0.0.1:17402"
	c, err := NewClient(r, b, true)
	if err != nil {
		t.Fatalf("rejected development loopback origins on one hostname, error %v", err)
	}
	defer c.CloseIdleConnections()
}

func TestRejectsEquivalentHMACKeys(t *testing.T) {
	r, b := testRemittance, testBank
	r.BaseURL, b.BaseURL = "https://remittance.example.test", "https://bank.example.test"
	b.Key = append(bytes.Clone(r.Key), 0)
	if _, err := NewClient(r, b, false); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted zero-padded copy of the remittance key")
	}
}
