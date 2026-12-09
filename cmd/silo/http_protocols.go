package main

import "net/http"

// apiServerProtocols returns the HTTP protocols accepted by the main API
// listener, which serves both LAN TLS (via lantls.Listener) and plaintext TCP
// on the same port. TLS connections negotiate h2 or HTTP/1.1 via ALPN;
// plaintext connections speak HTTP/1.1 (including WebSocket upgrades) or h2c
// when a client sends the HTTP/2 prior-knowledge connection preface.
func apiServerProtocols() *http.Protocols {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	p.SetUnencryptedHTTP2(true)
	return &p
}

// plaintextServerProtocols returns the HTTP protocols accepted by Silo's
// plaintext listeners (Jellyfin compat, Audiobookshelf compat, and standalone
// proxy/transcode modes): HTTP/1.1 (preserving WebSocket upgrades) plus
// unencrypted HTTP/2 (h2c) for proxies and clients that send the HTTP/2
// connection preface.
func plaintextServerProtocols() *http.Protocols {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	return &p
}
