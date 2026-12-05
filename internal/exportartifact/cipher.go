// Package exportartifact stores account exports as authenticated ciphertext.
// It never holds a domain decryption key or authorizes a user's export request.
package exportartifact

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"io"
	"regexp"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/accountexport"
)

const maxEnvelopePlaintext = 2 << 20

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)
var datasetID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}\.[a-z][a-z0-9_-]{0,63}$`)

type Cipher struct {
	keys   map[int]cipher.AEAD
	active int
	random io.Reader
}

type envelope struct {
	Version    int    `json:"version"`
	KeyVersion int    `json:"key_version"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

type additionalData struct {
	Version    int                         `json:"version"`
	KeyVersion int                         `json:"key_version"`
	Scope      accountexport.ArtifactScope `json:"scope"`
	Purpose    string                      `json:"purpose"`
	Ref        string                      `json:"ref"`
}

func NewCipher(keys map[int][]byte, activeVersion int) (*Cipher, error) {
	if len(keys) == 0 || len(keys) > 16 || activeVersion < 1 {
		return nil, accountexport.ErrInvalid
	}
	c := &Cipher{keys: make(map[int]cipher.AEAD, len(keys)), active: activeVersion, random: rand.Reader}
	for version, raw := range keys {
		if version < 1 || len(raw) != 32 {
			return nil, accountexport.ErrInvalid
		}
		block, err := aes.NewCipher(append([]byte(nil), raw...))
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		c.keys[version] = aead
	}
	if c.keys[activeVersion] == nil {
		return nil, accountexport.ErrInvalid
	}
	return c, nil
}

func validScope(s accountexport.ArtifactScope) bool {
	return identifier.MatchString(s.TenantID) && canonicalID(s.JobID) && identifier.MatchString(s.SubjectID) && (s.Country == "IN" || s.Country == "NG")
}

func canonicalID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func (c *Cipher) seal(scope accountexport.ArtifactScope, purpose, ref string, plaintext []byte) ([]byte, error) {
	if c == nil || !validScope(scope) || len(plaintext) > maxEnvelopePlaintext {
		return nil, accountexport.ErrInvalid
	}
	aead := c.keys[c.active]
	if aead == nil {
		return nil, accountexport.ErrUnavailable
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(c.random, nonce); err != nil {
		return nil, accountexport.ErrUnavailable
	}
	aad, err := json.Marshal(additionalData{Version: 1, KeyVersion: c.active, Scope: scope, Purpose: purpose, Ref: ref})
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{Version: 1, KeyVersion: c.active, Nonce: nonce, Ciphertext: aead.Seal(nil, nonce, plaintext, aad)})
}

func (c *Cipher) open(scope accountexport.ArtifactScope, purpose, ref string, encoded []byte) ([]byte, error) {
	if c == nil || !validScope(scope) || len(encoded) > 3<<20 {
		return nil, accountexport.ErrInvalid
	}
	var e envelope
	if json.Unmarshal(encoded, &e) != nil || e.Version != 1 {
		return nil, accountexport.ErrUnavailable
	}
	aead := c.keys[e.KeyVersion]
	if aead == nil || len(e.Nonce) != aead.NonceSize() || len(e.Ciphertext) < aead.Overhead() || len(e.Ciphertext) > maxEnvelopePlaintext+aead.Overhead() {
		return nil, accountexport.ErrUnavailable
	}
	aad, err := json.Marshal(additionalData{Version: 1, KeyVersion: e.KeyVersion, Scope: scope, Purpose: purpose, Ref: ref})
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, e.Nonce, e.Ciphertext, aad)
	if err != nil {
		return nil, accountexport.ErrUnavailable
	}
	return plain, nil
}

func (c *Cipher) SealDelegation(ctx context.Context, scope accountexport.ArtifactScope, session string, revision int64, credential []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !identifier.MatchString(session) || revision < 1 || len(credential) < 20 || len(credential) > 16384 {
		return nil, accountexport.ErrInvalid
	}
	ref, _ := json.Marshal(struct {
		Session  string `json:"session"`
		Revision int64  `json:"revision"`
	}{session, revision})
	return c.seal(scope, "DELEGATED_EXPORT_CREDENTIAL", string(ref), credential)
}

func (c *Cipher) OpenDelegation(ctx context.Context, scope accountexport.ArtifactScope, session string, revision int64, encoded []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !identifier.MatchString(session) || revision < 1 {
		return nil, accountexport.ErrInvalid
	}
	ref, _ := json.Marshal(struct {
		Session  string `json:"session"`
		Revision int64  `json:"revision"`
	}{session, revision})
	plain, err := c.open(scope, "DELEGATED_EXPORT_CREDENTIAL", string(ref), encoded)
	if err != nil || len(plain) < 20 || len(plain) > 16384 {
		return nil, accountexport.ErrUnavailable
	}
	return plain, nil
}

var _ accountexport.DelegationCipher = (*Cipher)(nil)
