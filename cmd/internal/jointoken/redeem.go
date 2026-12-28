package jointoken

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// JoinPath is the hub's public endpoint that redeems a join token.
const JoinPath = "/api/nodes/join"

// JoinRequest is what a Remote sends to redeem a token.
type JoinRequest struct {
	TokenID   string `json:"token_id"`
	Secret    string `json:"secret"`
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
	// APIPort is the port the Remote's API listens on inside the mesh.
	APIPort string `json:"api_port"`
}

// JoinResponse is the hub's answer.
type JoinResponse struct {
	NodeID string `json:"node_id"`
	// Status is "approved", or "pending" when the hub requires approval.
	Status string `json:"status"`
}

// Redeem enrolls this node with the hub named in t.
func Redeem(ctx context.Context, t Token, name, publicKey, apiPort string) (JoinResponse, error) {
	body, err := json.Marshal(JoinRequest{
		TokenID: t.ID, Secret: t.Secret, Name: name, PublicKey: publicKey, APIPort: apiPort,
	})
	if err != nil {
		return JoinResponse{}, err
	}
	url := strings.TrimRight(t.HubAPI, "/") + JoinPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return JoinResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := HTTPClient(t.HubCertSHA256).Do(req)
	if err != nil {
		return JoinResponse{}, fmt.Errorf("reach hub at %s: %w", t.HubAPI, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return JoinResponse{}, fmt.Errorf("hub refused the join token (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out JoinResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return JoinResponse{}, fmt.Errorf("decode hub response: %w", err)
	}
	return out, nil
}
