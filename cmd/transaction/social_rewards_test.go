package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"testing"
)

func TestCreatorKeyringPreservesRotationAndRejectsAmbiguousOrInvalidSecrets(t *testing.T) {
	old := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	current := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	valid := fmt.Sprintf(`{"current_key_id":"creator-new","keys":[{"id":"creator-old","key_base64":%q},{"id":"creator-new","key_base64":%q}]}`, old, current)
	keys, id, e := decodeCreatorKeys([]byte(valid))
	if e != nil || id != "creator-new" || len(keys) != 2 || !bytes.Equal(keys["creator-old"], bytes.Repeat([]byte{1}, 32)) {
		t.Fatal("rotation history lost", id, e)
	}
	for _, raw := range []string{
		`{}`, valid + `{}`,
		fmt.Sprintf(`{"current_key_id":"missing","keys":[{"id":"creator-old","key_base64":%q}]}`, old),
		fmt.Sprintf(`{"current_key_id":"creator-old","keys":[{"id":"creator-old","key_base64":%q},{"id":"creator-old","key_base64":%q}]}`, old, current),
		`{"current_key_id":"creator-old","keys":[{"id":"creator-old","key_base64":"invalid"}]}`,
		`{"current_key_id":"creator-old","keys":[],"client_device":"untrusted"}`,
	} {
		if _, _, e := decodeCreatorKeys([]byte(raw)); e == nil {
			t.Fatal("invalid keyring accepted")
		}
	}
}
