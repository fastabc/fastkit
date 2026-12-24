package httpx

import (
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

var inlineSafe = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
	"image/avif": true, "image/x-icon": true,
	"video/mp4": true, "video/webm": true, "video/quicktime": true, "video/x-m4v": true,
	"audio/mpeg": true, "audio/wav": true, "audio/ogg": true, "audio/flac": true,
	"audio/mp4": true, "audio/aac": true,
	"text/plain": true, "application/pdf": true,
}

// UntrustedObject describes a user-uploaded payload served as passive content.
type UntrustedObject struct {
	MIMEType string
	Filename string
	ModTime  time.Time
	ETag     string
	Body     io.ReadSeeker
	Download bool
	CORP     string // defaults to "same-origin"
}

// SetPassiveHeaders applies defense-in-depth headers blocking script execution.
func SetPassiveHeaders(h http.Header, corp string) {
	// Invalid policy tokens are ignored by browsers. Fall back to the
	// strict default rather than emitting an ineffective isolation header.
	corp = strings.Trim(corp, " \t")
	switch corp {
	case "same-origin", "same-site", "cross-origin":
	default:
		corp = "same-origin"
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cross-Origin-Resource-Policy", corp)
}

// ServeUntrusted streams an untrusted object enforcing passive headers and a
// strict inline MIME allowlist (SVG/HTML/XML/JS are forced to attachment).
func ServeUntrusted(w http.ResponseWriter, r *http.Request, o UntrustedObject) {
	h := w.Header()
	SetPassiveHeaders(h, o.CORP)
	if o.Body == nil {
		http.Error(w, "object body is unavailable", http.StatusInternalServerError)
		return
	}

	ctype := strings.TrimSpace(o.MIMEType)
	base, _, err := mime.ParseMediaType(ctype)
	if err != nil || base == "" {
		ctype = "application/octet-stream"
		base = "application/octet-stream"
	}
	h.Set("Content-Type", ctype)
	if o.ETag != "" {
		h.Set("ETag", o.ETag)
	}
	if o.Download || !inlineSafe[base] {
		cd := "attachment"
		if strings.TrimSpace(o.Filename) != "" {
			if formatted := mime.FormatMediaType("attachment", map[string]string{"filename": o.Filename}); formatted != "" {
				cd = formatted
			}
		}
		h.Set("Content-Disposition", cd)
	}
	http.ServeContent(w, r, "", o.ModTime, o.Body)
}
