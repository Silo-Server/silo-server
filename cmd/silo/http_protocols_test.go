package main

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestServerProtocolsConfiguration(t *testing.T) {
	apiProtos := apiServerProtocols()
	if !apiProtos.HTTP1() || !apiProtos.HTTP2() || !apiProtos.UnencryptedHTTP2() {
		t.Fatalf("apiServerProtocols() = %v, want HTTP1 + HTTP2 + UnencryptedHTTP2", apiProtos)
	}

	plainProtos := plaintextServerProtocols()
	if !plainProtos.HTTP1() || plainProtos.HTTP2() || !plainProtos.UnencryptedHTTP2() {
		t.Fatalf("plaintextServerProtocols() = %v, want HTTP1 + UnencryptedHTTP2", plainProtos)
	}

	absSrv := newAudiobookshelfListener("127.0.0.1:0", noopABSMounter{}, nil, nil, nil)
	if absSrv.Protocols == nil || !absSrv.Protocols.HTTP1() || !absSrv.Protocols.UnencryptedHTTP2() {
		t.Fatalf("absSrv.Protocols = %v, want HTTP1 + UnencryptedHTTP2", absSrv.Protocols)
	}
}

func TestPlaintextServerProtocolsServeHTTP1H2CAndWebSocket(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.WriteMessage(mt, data)
	})

	srv := &http.Server{
		Handler:           mux,
		Protocols:         plaintextServerProtocols(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := ln.Addr().String()

	// HTTP/1.1
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/hello")
	if err != nil {
		t.Fatalf("HTTP/1.1 GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 1 || string(body) != "HTTP/1.1" {
		t.Fatalf("HTTP/1.1: proto=%s body=%q", resp.Proto, body)
	}

	// h2c (unencrypted HTTP/2)
	var h2cOnly http.Protocols
	h2cOnly.SetUnencryptedHTTP2(true)
	h2cClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Protocols: &h2cOnly},
	}
	resp, err = h2cClient.Get("http://" + addr + "/hello")
	if err != nil {
		t.Fatalf("h2c GET: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || string(body) != "HTTP/2.0" {
		t.Fatalf("h2c: proto=%s body=%q", resp.Proto, body)
	}

	// WebSocket Upgrade over HTTP/1.1
	conn, wsResp, err := (&websocket.Dialer{HandshakeTimeout: 5 * time.Second}).Dial("ws://"+addr+"/ws", nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	if wsResp != nil && wsResp.Body != nil {
		_ = wsResp.Body.Close()
	}
	defer func() { _ = conn.Close() }()
	if err := conn.WriteMessage(websocket.TextMessage, []byte("ok")); err != nil {
		t.Fatalf("ws write: %v", err)
	}
	if _, got, err := conn.ReadMessage(); err != nil || string(got) != "ok" {
		t.Fatalf("ws read = %q, %v; want ok", got, err)
	}
}
