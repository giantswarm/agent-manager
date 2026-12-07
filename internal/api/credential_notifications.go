package api

import (
	"context"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

// credentialWatchTimeout bounds how long a session waits for a person to save
// a credential-api operation before no completion is sent.
const credentialWatchTimeout = 15 * time.Minute

// notifyCredentialComplete sends notifications/elicitation/complete for
// elicitationID to the session in ctx, the one that received the URL
// elicitation, once the person saved credential-api's operation, so that the
// client may repeat the call (MCP 2025-11-25, client/elicitation).
func (t *orgTools) notifyCredentialComplete(ctx context.Context, elicitationID string) {
	session := mcpserver.ClientSessionFromContext(ctx)
	if session == nil || t.server == nil {
		return
	}
	if _, active := t.credentialWatches.LoadOrStore(elicitationID, struct{}{}); active {
		return
	}
	go func() {
		defer t.credentialWatches.Delete(elicitationID)
		watch, cancel := context.WithTimeout(t.lifecycle, credentialWatchTimeout)
		defer cancel()
		if t.svc.AwaitCredentialOperation(watch, elicitationID) {
			_ = t.server.SendElicitationComplete(watch, session, elicitationID)
		}
	}()
}
