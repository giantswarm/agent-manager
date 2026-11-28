package principal

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const client = "bumblebee-principal"

func TestDexClientSubject(t *testing.T) {
	raw, err := base64.RawURLEncoding.DecodeString(DexClientSubject(client))
	require.NoError(t, err)
	assert.Equal(t, append([]byte{0x0a, 19}, client...), raw)

	long := strings.Repeat("a", 200)
	raw, err = base64.RawURLEncoding.DecodeString(DexClientSubject(long))
	require.NoError(t, err)
	assert.Equal(t, []byte{0x0a, 0xc8, 0x01}, raw[:3], "a length of 128 or more is a two-byte varint")

	for _, id := range []string{client, long} {
		got, ok := clientOfSubject(DexClientSubject(id))
		assert.True(t, ok)
		assert.Equal(t, id, got)
	}
	person := base64.RawURLEncoding.EncodeToString([]byte("\x0a\x05alice\x12\x04ldap"))
	_, ok := clientOfSubject(person)
	assert.False(t, ok, "a person's subject names a connector")
	_, ok = clientOfSubject("not-base64!")
	assert.False(t, ok)
}
