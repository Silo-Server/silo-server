// Package wsconn bounds what a client can make the server hold in memory when
// it reads from a gorilla WebSocket that negotiated permessage-deflate.
//
// Gorilla's SetReadLimit counts the bytes on the wire. With compression
// negotiated, a message within that limit can still inflate about a
// thousandfold (DEFLATE's maximum ratio is 1032:1) as ReadMessage or ReadJSON
// buffers it, so every upgrader that enables compression reads through this
// package with the same limit it passes to SetReadLimit.
package wsconn

import (
	"bytes"
	"compress/flate"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/gorilla/websocket"
)

// closeWriteWait matches the deadline gorilla gives its own 1009 close.
const closeWriteWait = time.Second

// CompressionMinBytes is the smallest payload that benefits from RFC 7692
// permessage-deflate. Smaller frames (heartbeats, acks, keepalives) inflate on
// the wire once the DEFLATE framing overhead is added, so they are written
// uncompressed.
const CompressionMinBytes = 256

// MessageReader, JSONReader, and MessageWriter are the narrow socket interfaces
// handlers hold so tests can fake a connection. Only a real *websocket.Conn
// compresses or decompresses, so the helpers below apply compression controls
// and bounds to *websocket.Conn and forward everything else as it is.
type (
	MessageReader interface{ ReadMessage() (int, []byte, error) }
	JSONReader    interface{ ReadJSON(any) error }
	MessageWriter interface{ WriteMessage(int, []byte) error }
)

// ConfigureCompression sets gorilla's permessage-deflate level to
// flate.DefaultCompression (level 6) instead of its level-1 BestSpeed default.
// Must be called before concurrent writers use conn.
func ConfigureCompression(conn *websocket.Conn) {
	if conn == nil {
		return
	}
	_ = conn.SetCompressionLevel(flate.DefaultCompression)
}

// WriteMessage writes a WebSocket data message, enabling per-message write
// compression on *websocket.Conn only when len(data) >= CompressionMinBytes.
// Callers must serialize data writes on conn, matching gorilla/websocket's
// concurrency rules.
func WriteMessage(conn MessageWriter, messageType int, data []byte) error {
	if ws, ok := conn.(*websocket.Conn); ok && ws != nil {
		ws.EnableWriteCompression(len(data) >= CompressionMinBytes)
	}
	return conn.WriteMessage(messageType, data)
}

// WriteJSON marshals v as compact JSON and sends it via WriteMessage so small
// frames bypass permessage-deflate.
func WriteJSON(conn MessageWriter, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteMessage(conn, websocket.TextMessage, data)
}

// ReadMessage is (*websocket.Conn).ReadMessage with the message bounded to
// limit bytes after decompression. A longer message fails the read with
// websocket.ErrReadLimit after a 1009 (message too big) close, as gorilla
// answers a message over its read limit.
func ReadMessage(conn MessageReader, limit int64) (int, []byte, error) {
	ws, ok := conn.(*websocket.Conn)
	if !ok {
		return conn.ReadMessage()
	}
	messageType, r, err := ws.NextReader()
	if err != nil {
		return messageType, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return messageType, nil, err
	}
	if int64(len(data)) > limit {
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseMessageTooBig, ""), time.Now().Add(closeWriteWait))
		return messageType, nil, websocket.ErrReadLimit
	}
	return messageType, data, nil
}

// ReadJSON is (*websocket.Conn).ReadJSON with ReadMessage's bound.
func ReadJSON(conn JSONReader, v any, limit int64) error {
	ws, ok := conn.(*websocket.Conn)
	if !ok {
		return conn.ReadJSON(v)
	}
	_, data, err := ReadMessage(ws, limit)
	if err != nil {
		return err
	}
	err = json.NewDecoder(bytes.NewReader(data)).Decode(v)
	if errors.Is(err, io.EOF) {
		// An empty message, reported as gorilla's ReadJSON does.
		err = io.ErrUnexpectedEOF
	}
	return err
}
