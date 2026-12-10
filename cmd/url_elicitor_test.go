package cmd

import (
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestURLElicitor(t *testing.T) {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	key := base64.StdEncoding.EncodeToString(secret)
	tests := []struct {
		name        string
		files       map[string]string
		wantRelay   bool
		wantErrPart string
	}{
		{name: "no key: muster's URL interactions are not relayed"},
		{name: "OAUTH_ENCRYPTION_KEY_FILE", files: map[string]string{"OAUTH_ENCRYPTION_KEY_FILE": key}, wantRelay: true},
		{name: "deprecated OAUTH_REQUEST_STATE_KEY_FILE", files: map[string]string{"OAUTH_REQUEST_STATE_KEY_FILE": key}, wantRelay: true},
		{name: "a key that is not 32 bytes", files: map[string]string{"OAUTH_ENCRYPTION_KEY_FILE": "short"}, wantErrPart: "OAUTH_ENCRYPTION_KEY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, name := range []string{"OAUTH_ENCRYPTION_KEY", "OAUTH_REQUEST_STATE_KEY", "OAUTH_REQUEST_STATE_PREVIOUS_KEY"} {
				t.Setenv(name, "")
				t.Setenv(name+"_FILE", "")
			}
			dir := t.TempDir()
			for name, value := range tt.files {
				path := filepath.Join(dir, name)
				require.NoError(t, os.WriteFile(path, []byte(value+"\n"), 0o600))
				t.Setenv(name, path)
			}

			elicitor, err := urlElicitor(slog.New(slog.DiscardHandler))

			if tt.wantErrPart != "" {
				require.ErrorContains(t, err, tt.wantErrPart)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantRelay, elicitor != nil)
		})
	}
}
