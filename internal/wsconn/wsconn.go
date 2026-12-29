// Package wsconn bounds what a client can make the server hold in memory when
// it reads from a gorilla WebSocket that negotiated permessage-deflate.
//
// Gorilla's SetReadLimit counts the bytes on the wire. With compression
// negotiated, a message within that limit can still inflate about a
// thousandfold (DEFLATE's maximum ratio is 1032:1) as ReadMessage or ReadJSON
// buffers it, so every upgrader that enables compression reads through this
// package with the same limit it passes to SetReadLimit.
//
// WriteMessage and WriteJSON send small messages uncompressed, where
// permessage-deflate would add bytes rather than save them.
package wsconn

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// closeWriteWait matches the deadline gorilla gives its own 1009 close.
const closeWriteWait = time.Second

// compressionMinBytes is the smallest message worth compressing. Below it
// (heartbeats, acks, keepalives) the DEFLATE framing costs more than it saves.
const compressionMinBytes = 256

// maxPooledJSONBuffer caps the encode buffers WriteJSON returns to its pool, so
// one large snapshot doesn't pin a large buffer for the life of the process.
const maxPooledJSONBuffer = 64 << 10

var jsonBuffers sync.Pool

// MessageReader, JSONReader, and MessageWriter are the narrow socket interfaces
// handlers hold so tests can fake a connection. Only a real *websocket.Conn
// compresses or decompresses, so the functions below bound and toggle that and
// pass anything else through as it is.
type (
	MessageReader interface{ ReadMessage() (int, []byte, error) }
	JSONReader    interface{ ReadJSON(any) error }
	MessageWriter interface{ WriteMessage(int, []byte) error }
)

// WriteMessage is conn.WriteMessage with compression turned off for a message
// shorter than compressionMinBytes. Compression applies only when the
// connection negotiated it. Callers serialize writes, as gorilla requires.
func WriteMessage(conn MessageWriter, messageType int, data []byte) error {
	ws, ok := conn.(*websocket.Conn)
	if !ok {
		return conn.WriteMessage(messageType, data)
	}
	if len(data) < compressionMinBytes {
		ws.EnableWriteCompression(false)
		return ws.WriteMessage(messageType, data)
	}
	ws.EnableWriteCompression(true)
	// gorilla's WriteMessage returns on a failed write without closing the
	// message writer, so its pooled compressor is never released. Close it on
	// every path and report the first error.
	w, err := ws.NextWriter(messageType)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	if closeErr := w.Close(); err == nil {
		err = closeErr
	}
	return err
}

// WriteJSON sends v through WriteMessage as compact JSON, without the trailing
// newline (*websocket.Conn).WriteJSON adds. It encodes into a pooled buffer
// because the compression decision needs the encoded length up front.
func WriteJSON(conn MessageWriter, v any) error {
	buf, ok := jsonBuffers.Get().(*bytes.Buffer)
	if !ok {
		buf = new(bytes.Buffer)
	}
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledJSONBuffer {
			jsonBuffers.Put(buf)
		}
	}()
	if err := json.NewEncoder(buf).Encode(v); err != nil {
		return err
	}
	return WriteMessage(conn, websocket.TextMessage, bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}))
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
