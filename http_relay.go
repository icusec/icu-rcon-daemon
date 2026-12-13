package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"
)

// Forward only to a configured loopback service. Preserve the original request
// so the service can authenticate both the proxy and the destination.
func (p *sessionPool) forwardHTTP(w http.ResponseWriter, r *http.Request, port int, body any) bool {
	dst, ok := p.httpRelays[port]
	if !ok {
		return false
	}
	data, err := json.Marshal(body)
	if err == nil {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(dst)+"/internal/rcon", bytes.NewReader(data))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			resp, err := relayClient.Do(req)
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var result json.RawMessage
					if json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&result) == nil {
						writeJSON(w, r, result)
						return true
					}
				}
			}
		}
	}
	writeJSON(w, r, RCONResponse{Status: 0, Msg: "RCON relay unavailable"})
	return true
}

var relayClient = &http.Client{
	Timeout:       45 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}
