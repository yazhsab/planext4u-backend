package social

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"regexp"
)

type creatorDeviceCipher struct {
	keys    map[string]cipher.AEAD
	current string
}

// SetCreatorDeviceKeys is startup-only. Device context is never returned by a
// creator DTO; missing keys prevent enrollment and new threshold credits.
func (s *PostgresService) SetCreatorDeviceKeys(keys map[string][]byte, current string) error {
	if len(keys) > 8 {
		return ErrInvalidRequest
	}
	c := &creatorDeviceCipher{keys: map[string]cipher.AEAD{}, current: current}
	for id, key := range keys {
		if !regexp.MustCompile(`^[A-Za-z0-9._:-]{8,64}$`).MatchString(id) || len(key) != 32 {
			return ErrInvalidRequest
		}
		derive := hmac.New(sha256.New, key)
		derive.Write([]byte("planext4u-social-creator-device-v1"))
		block, e := aes.NewCipher(derive.Sum(nil))
		if e != nil {
			return e
		}
		box, e := cipher.NewGCM(block)
		if e != nil {
			return e
		}
		c.keys[id] = box
	}
	if current != "" && c.keys[current] == nil {
		return ErrInvalidRequest
	}
	s.creatorDeviceCipher = c
	return nil
}
func creatorDeviceAAD(tenant, country, creator, enrollment string, revision int64) []byte {
	b, _ := json.Marshal(struct {
		Tenant, Country, Creator, Enrollment string
		Revision                             int64
	}{tenant, country, creator, enrollment, revision})
	return b
}
func (c *creatorDeviceCipher) seal(tenant, country, creator, enrollment, device string, revision int64) (string, []byte, error) {
	if c == nil || c.keys[c.current] == nil {
		return "", nil, ErrRewardsUnavailable
	}
	box := c.keys[c.current]
	nonce := make([]byte, box.NonceSize())
	if _, e := io.ReadFull(rand.Reader, nonce); e != nil {
		return "", nil, e
	}
	return c.current, box.Seal(nonce, nonce, []byte(device), creatorDeviceAAD(tenant, country, creator, enrollment, revision)), nil
}
func (c *creatorDeviceCipher) open(key, tenant, country, creator, enrollment string, revision int64, value []byte) (string, error) {
	if c == nil || c.keys[key] == nil {
		return "", ErrRewardsUnavailable
	}
	box := c.keys[key]
	if len(value) < box.NonceSize()+box.Overhead() {
		return "", ErrConflict
	}
	raw, e := box.Open(nil, value[:box.NonceSize()], value[box.NonceSize():], creatorDeviceAAD(tenant, country, creator, enrollment, revision))
	if e != nil {
		return "", ErrConflict
	}
	return string(raw), nil
}
