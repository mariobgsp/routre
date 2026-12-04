package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
)

type Gateway struct{ baseURL string }

func NewGateway(_, baseURL string) *Gateway { return &Gateway{baseURL: baseURL} }
func (g *Gateway) Status() (map[string]any, error) {
	req, err := http.NewRequest("GET", g.baseURL+"/v1/status", nil)
	if err != nil {
		return nil, err
	}
	if tok, err := os.ReadFile(os.ExpandEnv("$HOME/.routre/auth.tok")); err == nil {
		req.Header.Set("X-Routre-Key", string(tok))
		req.Header.Set("Authorization", "Bearer "+string(tok))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway %d: %s", resp.StatusCode, string(body))
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	return data, nil
}
