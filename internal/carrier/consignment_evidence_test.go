package carrier

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type consignmentEvidenceTestAccount struct {
	ConsignmentEvidenceAuthority
	signer ed25519.PrivateKey
}

func consignmentEvidenceFixture() (consignmentEvidenceTestAccount, ConsignmentEvidencePayload, time.Time) {
	now := time.Date(2026, 11, 7, 3, 20, 0, 1000, time.UTC)
	signer := ed25519.NewKeyFromSeed(bytes.Repeat([]byte("e"), ed25519.SeedSize))
	account := consignmentEvidenceTestAccount{signer: signer, ConsignmentEvidenceAuthority: ConsignmentEvidenceAuthority{
		ID: "bridge-provider-account-01", GenerationID: uuid.NewString(), TenantID: uuid.NewString(), Country: "IN", VendorID: uuid.NewString(),
		VerificationKey: signer.Public().(ed25519.PublicKey),
	}}
	return account, ConsignmentEvidencePayload{
		Kind: VerifiedProductConsignment, TenantID: account.TenantID, Country: account.Country, CustomerID: uuid.NewString(), VendorID: account.VendorID,
		OrderID: uuid.NewString(), ShipmentID: uuid.NewString(), OrderingRevision: 7, AuthorityID: account.ID, GenerationID: account.GenerationID,
		ConsignmentReference: "consignment-origin-1", EvidenceReference: "provider-evidence-1", ProviderRecordSHA256: strings.Repeat("a", 64),
		IssuedAt: now.Add(-time.Minute).Format(time.RFC3339Nano), ExpiresAt: now.Add(time.Minute).Format(time.RFC3339Nano),
	}, now
}

func signConsignmentFixture(t *testing.T, account consignmentEvidenceTestAccount, payload ConsignmentEvidencePayload) SignedConsignmentEvidence {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return signConsignmentBytes(account, body)
}

func signConsignmentBytes(account consignmentEvidenceTestAccount, body []byte) SignedConsignmentEvidence {
	return SignedConsignmentEvidence{AuthorityID: account.ID, GenerationID: account.GenerationID, Body: body,
		Signature: hex.EncodeToString(ed25519.Sign(account.signer, ConsignmentEvidenceSigningBytes(account.ID, account.GenerationID, body)))}
}

func newEvidenceVerifier(t *testing.T, clock func() time.Time, accounts ...consignmentEvidenceTestAccount) *ConsignmentEvidenceVerifier {
	t.Helper()
	var config ConsignmentEvidenceConfig
	config.Enabled = true
	for _, account := range accounts {
		config.Authorities = append(config.Authorities, account.ConsignmentEvidenceAuthority)
	}
	verifier, err := NewConsignmentEvidenceVerifier(config, clock)
	if err != nil {
		t.Fatal(err)
	}
	return verifier
}

func TestConsignmentEvidenceDefaultsOffAndUsesDedicatedVendorGeneration(t *testing.T) {
	account, payload, now := consignmentEvidenceFixture()
	signed := signConsignmentFixture(t, account, payload)
	clock := func() time.Time { return now }
	dormant, err := NewConsignmentEvidenceVerifier(ConsignmentEvidenceConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dormant.Verify(payload.request(), signed); !errors.Is(err, ErrDisabled) {
		t.Fatalf("default off: %v", err)
	}
	if _, _, err := (VerifiedConsignmentEvidence{}).CheckPrior(nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty verified result could claim admission: %v", err)
	}
	if _, err := NewConsignmentEvidenceVerifier(ConsignmentEvidenceConfig{Enabled: true}, clock); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("enabled without authority: %v", err)
	}
	rotated := account
	rotated.GenerationID = uuid.NewString()
	if _, err := NewConsignmentEvidenceVerifier(ConsignmentEvidenceConfig{Enabled: true, Authorities: []ConsignmentEvidenceAuthority{account.ConsignmentEvidenceAuthority, rotated.ConsignmentEvidenceAuthority}}, clock); !errors.Is(err, ErrInvalid) {
		t.Fatalf("credential reused across generations: %v", err)
	}
	rotated.signer = ed25519.NewKeyFromSeed(bytes.Repeat([]byte("f"), ed25519.SeedSize))
	rotated.VerificationKey = rotated.signer.Public().(ed25519.PublicKey)
	verifier := newEvidenceVerifier(t, clock, account, rotated)
	if _, err := verifier.Verify(payload.request(), signed); err != nil {
		t.Fatalf("configured evidence generation: %v", err)
	}
	for name, change := range map[string]func(*CustodyRequest){
		"tenant":     func(r *CustodyRequest) { r.Scope.TenantID = uuid.NewString() },
		"country":    func(r *CustodyRequest) { r.Scope.Country = "NG" },
		"vendor":     func(r *CustodyRequest) { r.Scope.VendorID = uuid.NewString() },
		"provider":   func(r *CustodyRequest) { r.AuthorityID = "different-provider-account" },
		"generation": func(r *CustodyRequest) { r.GenerationID = rotated.GenerationID },
	} {
		t.Run(name, func(t *testing.T) {
			other := payload.request()
			change(&other)
			if _, err := verifier.Verify(other, signed); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("expected exact startup scope: %v", err)
			}
		})
	}
	forged := signed
	callbackFrame := append([]byte("p4u-carrier-callback-v1\n"+signed.AuthorityID+"\n"+signed.GenerationID+"\n"+payload.IssuedAt+"\n"), signed.Body...)
	forged.Signature = hex.EncodeToString(ed25519.Sign(account.signer, callbackFrame))
	if _, err := verifier.Verify(payload.request(), forged); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("delivery callback signature reused as consignment evidence: %v", err)
	}
	forged = signConsignmentBytes(rotated, signed.Body)
	if _, err := verifier.Verify(payload.request(), forged); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("a later generation signed an earlier request: %v", err)
	}
	attacker := account
	attacker.signer = ed25519.NewKeyFromSeed(account.VerificationKey)
	if _, err := verifier.Verify(payload.request(), signConsignmentBytes(attacker, signed.Body)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("a runtime with only the verification key minted evidence: %v", err)
	}
	// The verifier keeps a copy of startup public key bytes and does not trust later
	// mutations to the configuration handed in by its assembler.
	account.VerificationKey[0] ^= 1
	if _, err := verifier.Verify(payload.request(), signed); err != nil {
		t.Fatalf("configured key alias was mutable: %v", err)
	}
}

func TestConsignmentEvidenceBindsExactCanonicalProductTerms(t *testing.T) {
	account, payload, now := consignmentEvidenceFixture()
	verifier := newEvidenceVerifier(t, func() time.Time { return now }, account)
	signed := signConsignmentFixture(t, account, payload)
	verified, err := verifier.Verify(payload.request(), signed)
	if err != nil {
		t.Fatal(err)
	}
	receipt, replayed, err := verified.CheckPrior(nil)
	digest := sha256.Sum256(signed.Body)
	keyDigest := sha256.Sum256(account.VerificationKey)
	if err != nil || replayed || receipt.Request != payload.request() || receipt.EvidenceReference != payload.EvidenceReference ||
		receipt.ProviderRecordSHA256 != payload.ProviderRecordSHA256 || receipt.AttestationSHA256 != hex.EncodeToString(digest[:]) ||
		receipt.VerificationKeySHA256 != hex.EncodeToString(keyDigest[:]) {
		t.Fatalf("incorrect exact receipt: replay=%v err=%v", replayed, err)
	}
	for name, change := range map[string]func(*ConsignmentEvidencePayload){
		"tenant":      func(p *ConsignmentEvidencePayload) { p.TenantID = uuid.NewString() },
		"country":     func(p *ConsignmentEvidencePayload) { p.Country = "NG" },
		"customer":    func(p *ConsignmentEvidencePayload) { p.CustomerID = uuid.NewString() },
		"vendor":      func(p *ConsignmentEvidencePayload) { p.VendorID = uuid.NewString() },
		"order":       func(p *ConsignmentEvidencePayload) { p.OrderID = uuid.NewString() },
		"shipment":    func(p *ConsignmentEvidencePayload) { p.ShipmentID = uuid.NewString() },
		"aggregate":   func(p *ConsignmentEvidencePayload) { p.ShipmentID = "" },
		"revision":    func(p *ConsignmentEvidencePayload) { p.OrderingRevision++ },
		"account":     func(p *ConsignmentEvidencePayload) { p.AuthorityID = "another-account" },
		"generation":  func(p *ConsignmentEvidencePayload) { p.GenerationID = uuid.NewString() },
		"consignment": func(p *ConsignmentEvidencePayload) { p.ConsignmentReference = "different-consignment" },
	} {
		t.Run(name, func(t *testing.T) {
			other := payload
			change(&other)
			if _, err := verifier.Verify(payload.request(), signConsignmentFixture(t, account, other)); !errors.Is(err, ErrConflict) {
				t.Fatalf("valid signature with a different binding: %v", err)
			}
		})
	}
	t.Run("explicit aggregate", func(t *testing.T) {
		aggregate := payload
		aggregate.ShipmentID = ""
		wire := signConsignmentFixture(t, account, aggregate)
		if _, err := verifier.Verify(aggregate.request(), wire); err != nil {
			t.Fatalf("canonical unpartitioned Product should verify: %v", err)
		}
		missing := bytes.Replace(wire.Body, []byte(`"shipment_id":"",`), nil, 1)
		if _, err := verifier.Verify(aggregate.request(), signConsignmentBytes(account, missing)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("omitted shipment is ambiguous: %v", err)
		}
	})
	for name, raw := range map[string][]byte{
		"duplicate key": append(append([]byte(nil), signed.Body[:len(signed.Body)-1]...), []byte(`,"ordering_revision":7}`)...),
		"unknown key":   append(append([]byte(nil), signed.Body[:len(signed.Body)-1]...), []byte(`,"provider_token":"unsafe"}`)...),
		"trailing JSON": append(append([]byte(nil), signed.Body...), []byte(`{}`)...),
		"whitespace":    append(append([]byte(nil), signed.Body...), ' '),
		"fraction":      bytes.Replace(signed.Body, []byte(`"ordering_revision":7`), []byte(`"ordering_revision":7.0`), 1),
		"size":          bytes.Repeat([]byte("x"), maxConsignmentEvidenceSize+1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := verifier.Verify(payload.request(), signConsignmentBytes(account, raw)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("malformed wire body admitted: %v", err)
			}
		})
	}
	tampered := signed
	tampered.Body = bytes.Replace(signed.Body, []byte(payload.EvidenceReference), []byte("different-evidence"), 1)
	if _, err := verifier.Verify(payload.request(), tampered); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("signed bytes changed: %v", err)
	}
}

func TestConsignmentEvidenceRejectsInvalidClaimsAndExpiresBeforeAdmission(t *testing.T) {
	account, payload, now := consignmentEvidenceFixture()
	verifier := newEvidenceVerifier(t, func() time.Time { return now }, account)
	for name, change := range map[string]func(*ConsignmentEvidencePayload){
		"unconfirmed":               func(p *ConsignmentEvidencePayload) { p.Kind = "PENDING" },
		"empty provider digest":     func(p *ConsignmentEvidencePayload) { p.ProviderRecordSHA256 = strings.Repeat("0", 64) },
		"uppercase provider digest": func(p *ConsignmentEvidencePayload) { p.ProviderRecordSHA256 = strings.Repeat("A", 64) },
		"invalid reference":         func(p *ConsignmentEvidencePayload) { p.EvidenceReference = "private/name" },
		"expiry precedes issue":     func(p *ConsignmentEvidencePayload) { p.ExpiresAt = now.Add(-2 * time.Minute).Format(time.RFC3339Nano) },
		"excess TTL":                func(p *ConsignmentEvidencePayload) { p.ExpiresAt = now.Add(5 * time.Minute).Format(time.RFC3339Nano) },
		"noncanonical time":         func(p *ConsignmentEvidencePayload) { p.ExpiresAt = strings.Replace(p.ExpiresAt, "Z", "+00:00", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			other := payload
			change(&other)
			if _, err := verifier.Verify(payload.request(), signConsignmentFixture(t, account, other)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid claim accepted: %v", err)
			}
		})
	}
	for _, change := range []func(*CustodyRequest){
		func(r *CustodyRequest) { r.ExpectedRevision = maxExactInteger + 1 },
		func(r *CustodyRequest) { r.ExpectedRevision = 0 },
		func(r *CustodyRequest) { r.Scope.OrderID = uuid.Nil.String() },
		func(r *CustodyRequest) { r.Scope.ShipmentID = uuid.Nil.String() },
	} {
		invalid := payload.request()
		change(&invalid)
		if _, err := verifier.Verify(invalid, signConsignmentFixture(t, account, payload)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid expected owner scope: %v", err)
		}
	}
	future := payload
	future.IssuedAt = now.Add(time.Microsecond).Format(time.RFC3339Nano)
	if _, err := verifier.Verify(future.request(), signConsignmentFixture(t, account, future)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("future issue accepted: %v", err)
	}
	signed := signConsignmentFixture(t, account, payload)
	verified, err := verifier.Verify(payload.request(), signed)
	if err != nil {
		t.Fatal(err)
	}
	receipt, _, err := verified.CheckPrior(nil)
	if err != nil {
		t.Fatal(err)
	}
	now = receipt.ExpiresAt
	if _, err := verifier.Verify(payload.request(), signed); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired evidence reached admission: %v", err)
	}
	if _, _, err := verified.CheckPrior([]ConsignmentEvidenceReceipt{receipt}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired verified object was replayable: %v", err)
	}
}

func TestConsignmentEvidenceExactReplayAndConflictsAcrossOwnerUniquenessKeys(t *testing.T) {
	account, payload, now := consignmentEvidenceFixture()
	verifier := newEvidenceVerifier(t, func() time.Time { return now }, account)
	authenticated := func(p ConsignmentEvidencePayload) VerifiedConsignmentEvidence {
		t.Helper()
		value, err := verifier.Verify(p.request(), signConsignmentFixture(t, account, p))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := authenticated(payload)
	original, replayed, err := first.CheckPrior(nil)
	if err != nil || replayed {
		t.Fatalf("new observation rejected: %v %v", replayed, err)
	}
	restarted := newEvidenceVerifier(t, func() time.Time { return now }, account)
	current, err := restarted.Verify(payload.request(), signConsignmentFixture(t, account, payload))
	if err != nil {
		t.Fatal(err)
	}
	got, replayed, err := current.CheckPrior([]ConsignmentEvidenceReceipt{original})
	if err != nil || !replayed || got != original {
		t.Fatalf("exact owner receipt after restart: %v %v", replayed, err)
	}
	for name, change := range map[string]func(*ConsignmentEvidencePayload){
		"source revision reused with different consignment": func(p *ConsignmentEvidencePayload) {
			p.ConsignmentReference, p.EvidenceReference = "new-consignment", "new-evidence"
		},
		"same consignment moved to different order": func(p *ConsignmentEvidencePayload) {
			p.OrderID, p.EvidenceReference = uuid.NewString(), "new-evidence"
		},
		"same provider evidence reused for different consignment": func(p *ConsignmentEvidencePayload) {
			p.OrderID, p.ConsignmentReference = uuid.NewString(), "new-consignment"
		},
		"re-signed original with a renewed expiry": func(p *ConsignmentEvidencePayload) {
			p.ExpiresAt = now.Add(2 * time.Minute).Format(time.RFC3339Nano)
		},
		"changed provider record": func(p *ConsignmentEvidencePayload) {
			p.ProviderRecordSHA256 = strings.Repeat("b", 64)
		},
	} {
		t.Run(name, func(t *testing.T) {
			other := payload
			change(&other)
			if _, _, err := authenticated(other).CheckPrior([]ConsignmentEvidenceReceipt{original}); !errors.Is(err, ErrConflict) {
				t.Fatalf("changed receipt admitted: %v", err)
			}
		})
	}
	rekeyed := account
	rekeyed.signer = ed25519.NewKeyFromSeed(bytes.Repeat([]byte("z"), ed25519.SeedSize))
	rekeyed.VerificationKey = rekeyed.signer.Public().(ed25519.PublicKey)
	updated := newEvidenceVerifier(t, func() time.Time { return now }, rekeyed)
	reissued, err := updated.Verify(payload.request(), signConsignmentFixture(t, rekeyed, payload))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := reissued.CheckPrior([]ConsignmentEvidenceReceipt{original}); !errors.Is(err, ErrConflict) {
		t.Fatalf("a rekeyed provider generation replayed its old receipt: %v", err)
	}
	if _, _, err := current.CheckPrior([]ConsignmentEvidenceReceipt{original, original}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate durable records could be admitted: %v", err)
	}
	contradiction := original
	contradiction.ProviderRecordSHA256 = strings.Repeat("b", 64)
	if _, _, err := current.CheckPrior([]ConsignmentEvidenceReceipt{original, contradiction}); !errors.Is(err, ErrConflict) {
		t.Fatalf("matching source receipt hid competing evidence: %v", err)
	}
	if _, _, err := current.CheckPrior(make([]ConsignmentEvidenceReceipt, 4)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unbounded or contradictory owner results: %v", err)
	}
}

func TestConsignmentEvidenceSharedCarrierGenerationSeparatesTwoVendors(t *testing.T) {
	first, firstPayload, now := consignmentEvidenceFixture()
	second := first
	second.VendorID = uuid.NewString()
	second.signer = ed25519.NewKeyFromSeed(bytes.Repeat([]byte("m"), ed25519.SeedSize))
	second.VerificationKey = second.signer.Public().(ed25519.PublicKey)
	secondPayload := firstPayload
	secondPayload.VendorID = second.VendorID
	secondPayload.OrderID = uuid.NewString()
	secondPayload.ShipmentID = uuid.NewString()
	secondPayload.ConsignmentReference = "consignment-other-vendor"
	secondPayload.EvidenceReference = "evidence-other-vendor"
	clock := func() time.Time { return now }
	verifier := newEvidenceVerifier(t, clock, first, second)
	verify := func(account consignmentEvidenceTestAccount, payload ConsignmentEvidencePayload) ConsignmentEvidenceReceipt {
		t.Helper()
		observation, err := verifier.Verify(payload.request(), signConsignmentFixture(t, account, payload))
		if err != nil {
			t.Fatal(err)
		}
		receipt, replayed, err := observation.CheckPrior(nil)
		if err != nil || replayed || receipt.Request != payload.request() {
			t.Fatalf("incorrect fresh receipt for own vendor: %v %v", replayed, err)
		}
		return receipt
	}
	firstReceipt, secondReceipt := verify(first, firstPayload), verify(second, secondPayload)
	if firstReceipt.Request.AuthorityID != secondReceipt.Request.AuthorityID || firstReceipt.Request.GenerationID != secondReceipt.Request.GenerationID ||
		firstReceipt.VerificationKeySHA256 == secondReceipt.VerificationKeySHA256 {
		t.Fatal("merchant receipts lost shared carrier identity or distinct key pins")
	}
	for name, attempt := range map[string]struct {
		signer   consignmentEvidenceTestAccount
		terms    ConsignmentEvidencePayload
		expected CustodyRequest
	}{
		"first original into second order":   {first, firstPayload, secondPayload.request()},
		"first signer forging second vendor": {first, secondPayload, secondPayload.request()},
		"second signer forging first vendor": {second, firstPayload, firstPayload.request()},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := verifier.Verify(attempt.expected, signConsignmentFixture(t, attempt.signer, attempt.terms)); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("another vendor's public key was selected: %v", err)
			}
		})
	}
	duplicateScope := second.ConsignmentEvidenceAuthority
	duplicateScope.VendorID = first.VendorID
	reusedKey := second.ConsignmentEvidenceAuthority
	reusedKey.VerificationKey = first.VerificationKey
	for _, bad := range []ConsignmentEvidenceAuthority{duplicateScope, reusedKey} {
		config := ConsignmentEvidenceConfig{Enabled: true, Authorities: []ConsignmentEvidenceAuthority{first.ConsignmentEvidenceAuthority, bad}}
		if _, err := NewConsignmentEvidenceVerifier(config, clock); !errors.Is(err, ErrInvalid) {
			t.Fatalf("duplicate scope or reused vendor key accepted: %v", err)
		}
	}
}
