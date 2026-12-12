package debugagent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPTransportStatsConcurrentSafeAndPublicFields(t *testing.T) {
	initInspectors()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	tr := &http.Transport{
		MaxIdleConns:        42,
		MaxIdleConnsPerHost: 7,
		MaxConnsPerHost:     19,
		IdleConnTimeout:     45 * time.Second,
		TLSHandshakeTimeout: 7 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	t.Cleanup(tr.CloseIdleConnections)

	const clientName = "m1-transport-race-client"
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	RegisterHttpClient(clientName, client)
	t.Cleanup(func() {
		httpClientRegistryMu.Lock()
		delete(httpClientRegistry, clientName)
		httpClientRegistryMu.Unlock()
	})

	// Hammer the transport concurrently while calling get_http_transport_stats via the registry.
	var wg sync.WaitGroup
	stop := make(chan struct{})

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					res := ExecuteTool("get_http_transport_stats", map[string]any{
						"client_name": clientName,
					})
					_, _ = json.Marshal(res)
				}
			}
		}()
	}

	var reqWG sync.WaitGroup
	for range 6 {
		reqWG.Add(1)
		go func() {
			defer reqWG.Done()
			for range 25 {
				resp, err := client.Get(srv.URL)
				if err != nil {
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}

	reqWG.Wait()
	close(stop)
	wg.Wait()

	// Verify output schema, public fields, null unavailable keys, and note.
	res, ok := ExecuteTool("get_http_transport_stats", map[string]any{
		"client_name": clientName,
	}).(map[string]any)
	if !ok {
		t.Fatalf("get_http_transport_stats returned %T, want map", res)
	}
	transports, ok := res["transports"].([]map[string]any)
	if !ok {
		t.Fatalf("transports = %T, want []map[string]any", res["transports"])
	}

	var found map[string]any
	for _, entry := range transports {
		if entry["name"] == clientName {
			found = entry
			break
		}
	}
	if found == nil {
		t.Fatalf("registered client %q not found in transports: %v", clientName, transports)
	}

	if found["max_idle_conns"] != 42 {
		t.Errorf("max_idle_conns = %v, want 42", found["max_idle_conns"])
	}
	if found["idle_conns_per_host"] != 7 {
		t.Errorf("idle_conns_per_host = %v, want 7", found["idle_conns_per_host"])
	}
	if found["max_conns_per_host"] != 19 {
		t.Errorf("max_conns_per_host = %v, want 19", found["max_conns_per_host"])
	}
	if found["idle_conn_timeout"] != "45s" {
		t.Errorf("idle_conn_timeout = %v, want 45s", found["idle_conn_timeout"])
	}
	if found["tls_handshake_timeout"] != "7s" {
		t.Errorf("tls_handshake_timeout = %v, want 7s", found["tls_handshake_timeout"])
	}
	if found["force_attempt_http2"] != true {
		t.Errorf("force_attempt_http2 = %v, want true", found["force_attempt_http2"])
	}
	if found["disable_keepalives"] != false {
		t.Errorf("disable_keepalives = %v, want false", found["disable_keepalives"])
	}

	// Keys that cannot be read safely via public API must still exist with nil (JSON null) and a note.
	for _, key := range []string{"idle_conn_hosts", "total_idle_conns"} {
		val, exists := found[key]
		if !exists {
			t.Errorf("expected key %q to remain present in transport entry", key)
		}
		if val != nil {
			t.Errorf("%s = %v (%T), want nil (JSON null)", key, val, val)
		}
	}
	note, _ := found["note"].(string)
	if note == "" {
		t.Errorf("expected non-empty note explaining why idle connection counts are null")
	}

	encoded, err := json.Marshal(found)
	if err != nil {
		t.Fatalf("json.Marshal(found) failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	for _, key := range []string{"idle_conn_hosts", "total_idle_conns"} {
		v, exists := decoded[key]
		if !exists || v != nil {
			t.Errorf("JSON key %q = %v (exists=%v), want null", key, v, exists)
		}
	}
}

func TestOutboundSummaryReturnsStatusCodesCopyAndConcurrentSafe(t *testing.T) {
	initInspectors()

	codes := []int{http.StatusOK, http.StatusCreated, http.StatusNotFound, http.StatusInternalServerError}
	var counter atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(counter.Add(1)) % len(codes)
		w.WriteHeader(codes[idx])
	}))
	t.Cleanup(srv.Close)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)

	const clientName = "m1-outbound-summary-race-client"
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	RegisterHttpClient(clientName, client)
	t.Cleanup(func() {
		httpClientRegistryMu.Lock()
		delete(httpClientRegistry, clientName)
		httpClientRegistryMu.Unlock()
	})

	// Seed at least one tracked call.
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("seed request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	// Mutating the returned status_codes map must NOT mutate globalOutboundStats.statusCodes.
	first, ok := ExecuteTool("get_outbound_summary", nil).(map[string]any)
	if !ok {
		t.Fatalf("get_outbound_summary returned %T, want map", first)
	}
	sc, ok := first["status_codes"].(map[int]int64)
	if !ok {
		t.Fatalf("status_codes = %T, want map[int]int64", first["status_codes"])
	}
	sc[999] = 12345

	second := ExecuteTool("get_outbound_summary", nil).(map[string]any)
	sc2 := second["status_codes"].(map[int]int64)
	if _, leaked := sc2[999]; leaked {
		t.Errorf("mutating returned status_codes leaked into internal stats map (found key 999)")
	}

	// Concurrent requests + get_outbound_summary + JSON marshaling must be race-free.
	var wg sync.WaitGroup
	stop := make(chan struct{})

	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					res := ExecuteTool("get_outbound_summary", nil)
					if _, err := json.Marshal(res); err != nil {
						t.Errorf("json.Marshal(get_outbound_summary) failed: %v", err)
					}
				}
			}
		}()
	}

	var reqWG sync.WaitGroup
	for range 6 {
		reqWG.Add(1)
		go func() {
			defer reqWG.Done()
			for range 25 {
				r, err := client.Get(srv.URL)
				if err != nil {
					continue
				}
				_, _ = io.Copy(io.Discard, r.Body)
				r.Body.Close()
			}
		}()
	}

	reqWG.Wait()
	close(stop)
	wg.Wait()
}
