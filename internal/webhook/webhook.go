// Package webhook signs and delivers push events to registered HTTP targets.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// SignatureHeader carries the HMAC-SHA256 hex digest of the JSON body.
const SignatureHeader = "X-Forge-Signature-256"

// Endpoint is one delivery target and its signing secret.
type Endpoint struct {
	URL    string
	Secret string
}

// Event is a push observed by the forge.
type Event struct {
	Repo       string
	OldRev     string
	NewRev     string
	RefName    string
	ReceivedAt time.Time
}

// Payload is the JSON body delivered to webhook targets.
type Payload struct {
	Event      string `json:"event"`
	Repo       string `json:"repo"`
	OldRev     string `json:"oldrev"`
	NewRev     string `json:"newrev"`
	RefName    string `json:"refname"`
	ReceivedAt string `json:"received_at"`
}

// Sign returns "sha256=<hex>" for the exact body bytes that will be sent.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
