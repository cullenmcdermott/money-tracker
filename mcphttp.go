package main

// Streamable HTTP MCP transport for a chat gateway: off unless MCP_ADDR is set, then a listener on its own port
// serving the minimum of the streamable HTTP transport at POST /mcp — one JSON reply per request, 202 for
// notifications, 405 for GET, a 1 MiB request limit. This port has no sign-in of its own: the gateway
// authenticates the owner and a network policy keeps everyone else out, so MCP_TOKEN (a Bearer token, compared
// in constant time) is required. Requests come from the same mcpClient.handle the stdio server uses; the
// fetcher answers its API GETs from the app's routes in process, so get() still checks the same path list
// (mcpPaths) and applies the same size cap (mcpMaxResult). The main port never serves /mcp.

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

const mcpMaxRequest = 1 << 20 // request body limit, same as the app's JSON API

// mcpHTTPServer builds the /mcp listener from MCP_ADDR, MCP_TOKEN and MCP_ORIGIN (comma-separated Origin values
// the gateway may send). Returns a nil server when MCP_ADDR is unset, and an error when MCP_ADDR is set
// without MCP_TOKEN: the port must never come up unauthenticated.
func mcpHTTPServer(a *app) (*http.Server, error) {
	addr := os.Getenv("MCP_ADDR")
	if addr == "" {
		return nil, nil
	}
	token := os.Getenv("MCP_TOKEN")
	if token == "" {
		return nil, errors.New("MCP_ADDR requires MCP_TOKEN: the /mcp listener has no sign-in of its own (the gateway authenticates the owner, a network policy keeps everyone else out)")
	}
	return &http.Server{
		Addr:              addr,
		Handler:           mcpHTTPHandler(a.routes(), token, csvSet(os.Getenv("MCP_ORIGIN"), false)),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		WriteTimeout:      30 * time.Second, // GETs answered in process; no /api/sync-style long writes here
	}, nil
}

// mcpHTTPHandler serves POST /mcp (the ServeMux answers every other method with 405). Each request runs through
// mcpClient.handle with an in-process fetch of the app's routes, behind the Bearer token and the Origin check.
func mcpHTTPHandler(routes http.Handler, token string, origins map[string]bool) http.Handler {
	m := &mcpClient{base: &url.URL{Scheme: "http", Host: "mcp.invalid"}, fetch: inProcessFetch(routes)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" && !origins[o] {
			jsonResponse(w, http.StatusForbidden, map[string]string{"error": "origin not allowed"})
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			jsonResponse(w, http.StatusUnauthorized, map[string]string{"error": "bearer token required"})
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpMaxRequest))
		if err != nil {
			jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "could not read the request body"})
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &req) != nil || req.Method == "" {
			jsonResponse(w, http.StatusBadRequest, map[string]string{"error": "expected a JSON-RPC request"})
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted) // notifications need no reply
			return
		}
		jsonResponse(w, http.StatusOK, m.reply(req.ID, req.Method, req.Params))
	})
	return mux
}

// inProcessFetch answers the requests get() builds without the network: it runs them against the app's routes
// handler and wraps the result as an HTTP response, so the response headers (X-Total-Count) come through.
// Only the GETs get() sends ever arrive; anything else is refused.
func inProcessFetch(routes http.Handler) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			return nil, fmt.Errorf("the app only receives GET requests from the MCP transport")
		}
		rec := &memResponse{}
		routes.ServeHTTP(rec, req)
		return &http.Response{
			StatusCode: rec.status, Status: fmt.Sprintf("%d %s", rec.status, http.StatusText(rec.status)),
			Header: rec.header, ContentLength: int64(len(rec.body)),
			Body: io.NopCloser(bytes.NewReader(rec.body)),
		}, nil
	}
}

// memResponse collects a handler's output instead of writing it to a socket, as an *http.Response.
type memResponse struct {
	header http.Header
	body   []byte
	status int
}

func (w *memResponse) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *memResponse) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.body = append(w.body, b...)
	return len(b), nil
}

func (w *memResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
