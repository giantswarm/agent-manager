package cmd

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"
)

type connectorsOptions struct {
	readOnly bool
	message  string
}

func (c *connectorsOptions) addFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.BoolVar(&c.readOnly, "connectors-read-only", envBool("AGENT_MANAGER_CONNECTORS_READ_ONLY", false), "Refuse set_organization_connector and connector deletion with --connectors-read-only-message (AGENT_MANAGER_CONNECTORS_READ_ONLY)")
	f.StringVar(&c.message, "connectors-read-only-message", envOr("AGENT_MANAGER_CONNECTORS_READ_ONLY_MESSAGE", ""), "The answer a refused organization connector write gets: where connectors are written instead. Required with --connectors-read-only, refused without it (AGENT_MANAGER_CONNECTORS_READ_ONLY_MESSAGE)")
}

// refusal is the message the writes are refused with, empty when they are
// served.
func (c connectorsOptions) refusal() (string, error) {
	message := strings.TrimSpace(c.message)
	switch {
	case !c.readOnly && message != "":
		return "", errors.New("--connectors-read-only-message is set without --connectors-read-only")
	case c.readOnly && message == "":
		return "", errors.New("--connectors-read-only needs --connectors-read-only-message: the answer a refused write gets")
	}
	if !c.readOnly {
		return "", nil
	}
	return message, nil
}
