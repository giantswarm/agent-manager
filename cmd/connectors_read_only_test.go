package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConnectorsOptionsRefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		options connectorsOptions
		want    string
		wantErr string
	}{
		"served":                         {},
		"read-only with a message":       {options: connectorsOptions{readOnly: true, message: " Use connector-manager. "}, want: "Use connector-manager."},
		"read-only without a message":    {options: connectorsOptions{readOnly: true}, wantErr: "--connectors-read-only needs --connectors-read-only-message"},
		"read-only with a blank message": {options: connectorsOptions{readOnly: true, message: "  "}, wantErr: "--connectors-read-only needs --connectors-read-only-message"},
		"a message without read-only":    {options: connectorsOptions{message: "Use connector-manager."}, wantErr: "--connectors-read-only-message is set without --connectors-read-only"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := tc.options.refusal()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
