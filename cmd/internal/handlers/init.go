package handlers

import (
	"net/http"

	"scutum/cmd/internal/utils"
	"scutum/cmd/internal/webhooks"
)

var (
	handlerLogger *utils.Logger
	proxyHMACKey  []byte
	webhookSender webhooks.Sender
)

// SetWebhookSender sets where handlers send webhook events (node.enrolled,
// user.created, auth.sso_login). Nil disables them.
func SetWebhookSender(s webhooks.Sender) {
	webhookSender = s
}

func emitWebhook(eventType string, payload map[string]any) {
	if webhookSender != nil {
		webhookSender.Send(webhooks.Event{Type: eventType, Payload: payload})
	}
}

// emitUserCreated fires user.created. source is how the account was made:
// "register", "admin", "scim" or "sso".
func emitUserCreated(userID, username, source string) {
	emitWebhook(webhooks.EventUserCreated, map[string]any{
		"user_id": userID, "username": username, "source": source,
	})
}

func SetLogger(logger *utils.Logger) {
	handlerLogger = logger
}

func GetLogger() *utils.Logger {
	return handlerLogger
}

func SetProxyHMACKey(key []byte) {
	proxyHMACKey = key
}

// audit records a security event using the package-level logger.
// It extracts actor identity from the request context automatically.
func audit(action string, r *http.Request, args ...any) {
	NewBaseHandler(nil).Audit(action, r, args...)
}
