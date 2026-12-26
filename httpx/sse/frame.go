// Package sse writes bounded JSON server-sent event frames. HTTP headers,
// flushing, heartbeats, authorization and replay are the caller's responsibility.
package sse

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// MaxFrameBytes bounds the uncompressed input, including field prefixes and
// delimiters. Insignificant JSON whitespace counts towards this limit.
const MaxFrameBytes = 1 << 20

var (
	// ErrFrameTooLarge reports an SSE frame whose encoded input exceeds MaxFrameBytes.
	ErrFrameTooLarge = errors.New("sse: frame exceeds size limit")
	// ErrInvalidFrame reports invalid UTF-8 or forbidden CR/LF/NUL field delimiters.
	ErrInvalidFrame = errors.New("sse: invalid UTF-8 or field delimiter")
)

// WriteJSON writes one UTF-8 SSE frame with compact, single-line JSON data.
// Empty id or event omits its field; an omitted id does not clear a client's
// last event ID. CR, LF, NUL and invalid UTF-8 are not permitted in fields.
// Validation errors leave w untouched. A write error may leave a partial
// frame on the wire; stop streaming rather than retrying it.
func WriteJSON(w io.Writer, id, event string, payload json.RawMessage) error {
	if len(payload) > MaxFrameBytes || len(id) > MaxFrameBytes || len(event) > MaxFrameBytes {
		return ErrFrameTooLarge
	}
	size := len("data: \n\n") + len(payload)
	if id != "" {
		size += len("id: \n") + len(id)
	}
	if event != "" {
		size += len("event: \n") + len(event)
	}
	if size > MaxFrameBytes {
		return ErrFrameTooLarge
	}
	if strings.ContainsAny(id, "\r\n\x00") || strings.ContainsAny(event, "\r\n\x00") ||
		!utf8.ValidString(id) || !utf8.ValidString(event) || !utf8.Valid(payload) {
		return ErrInvalidFrame
	}
	var frame bytes.Buffer
	frame.Grow(size)
	if id != "" {
		frame.WriteString("id: ")
		frame.WriteString(id)
		frame.WriteByte('\n')
	}
	if event != "" {
		frame.WriteString("event: ")
		frame.WriteString(event)
		frame.WriteByte('\n')
	}
	frame.WriteString("data: ")
	if err := json.Compact(&frame, payload); err != nil {
		return err
	}
	frame.WriteString("\n\n")
	n, err := w.Write(frame.Bytes())
	if err == nil && n != frame.Len() {
		return io.ErrShortWrite
	}
	return err
}
