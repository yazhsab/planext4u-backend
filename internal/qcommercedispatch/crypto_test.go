package qcommercedispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"testing"
	"time"
)

func TestDeliveryCodeCipherAndKeyedDigestBindScopeRevision(t *testing.T) {
	key := bytes.Repeat([]byte{3}, 32)
	pool, e := pgxpool.New(context.Background(), "postgres://synthetic:synthetic@127.0.0.1:1/synthetic?sslmode=disable")
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	service, e := NewService(pool, time.Now, Options{Keys: map[string][]byte{"synthetic-test-key": key}, CurrentKeyID: "synthetic-test-key"})
	if e != nil {
		t.Fatal(e)
	}
	tenant, task, customer := uuid.NewString(), uuid.NewString(), uuid.NewString()
	first, e := service.seal(tenant, "IN", task, customer, "000123", 1)
	if e != nil {
		t.Fatal(e)
	}
	second, _ := service.seal(tenant, "IN", task, customer, "000123", 1)
	if bytes.Equal(first, second) || bytes.Contains(first, []byte("000123")) {
		t.Fatal("code ciphertext is deterministic or plaintext")
	}
	if code, e := service.open("synthetic-test-key", tenant, "IN", task, customer, 1, first); e != nil || code != "000123" {
		t.Fatal("valid code did not decrypt", e)
	}
	digest, e := service.DeliveryCodeDigest("synthetic-test-key", tenant, "IN", task, customer, 1, "000123")
	if e != nil {
		t.Fatal(e)
	}
	plainHash := sha256.Sum256([]byte("000123"))
	jsonHash := sha256.Sum256([]byte(`"000123"`))
	if bytes.Equal(digest, plainHash[:]) || bytes.Equal(digest, jsonHash[:]) {
		t.Fatal("small OTP space can be enumerated without a runtime key")
	}
	for _, c := range []struct {
		tenant, country, task, customer string
		revision                        int64
	}{{uuid.NewString(), "IN", task, customer, 1}, {tenant, "NG", task, customer, 1}, {tenant, "IN", uuid.NewString(), customer, 1}, {tenant, "IN", task, uuid.NewString(), 1}, {tenant, "IN", task, customer, 2}} {
		if _, e := service.open("synthetic-test-key", c.tenant, c.country, c.task, c.customer, c.revision, first); e == nil {
			t.Fatal("cross-scope/revision code decrypted")
		}
		other, e := service.DeliveryCodeDigest("synthetic-test-key", c.tenant, c.country, c.task, c.customer, c.revision, "000123")
		if e != nil || bytes.Equal(digest, other) {
			t.Fatal("verification digest did not bind scope/revision", e)
		}
	}
	first[len(first)-1] ^= 1
	if _, e := service.open("synthetic-test-key", tenant, "IN", task, customer, 1, first); e == nil {
		t.Fatal("tampered ciphertext decrypted")
	}
}
func TestGeneratedDeliveryCodesPreserveSixDigitFormat(t *testing.T) {
	for range 10 {
		value, e := randomCode()
		if e != nil || len(value) != 6 {
			t.Fatal(e)
		}
		for _, r := range value {
			if r < '0' || r > '9' {
				t.Fatal("non-digit code")
			}
		}
	}
}
