package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServeUntrustedForcesAttachment(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x.svg", nil)
	ServeUntrusted(rec, req, UntrustedObject{
		MIMEType: "image/svg+xml",
		Filename: "evil.svg",
		Body:     strings.NewReader("<svg/>"),
	})
	if !strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("unsafe passive headers: %v", rec.Header())
	}
}

func TestPassiveHeadersFailClosedAndMissingBody(t *testing.T) {
	for _, value := range []string{"", "invalid-corp", "same-origin,cross-origin", "same-origin\r\n", "cross-origin\r\n"} {
		h := make(http.Header)
		SetPassiveHeaders(h, value)
		if h.Get("Cross-Origin-Resource-Policy") != "same-origin" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
			t.Fatal("ineffective passive isolation")
		}
	}
	for _, value := range []string{"same-origin", "same-site", "cross-origin"} {
		h := make(http.Header)
		SetPassiveHeaders(h, value)
		if h.Get("Cross-Origin-Resource-Policy") != value {
			t.Fatal("explicit valid CORP changed")
		}
	}
	w := httptest.NewRecorder()
	ServeUntrusted(w, httptest.NewRequest(http.MethodGet, "/missing", nil), UntrustedObject{MIMEType: "image/png"})
	if w.Code != http.StatusInternalServerError || w.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Fatal("missing object didn't fail safely")
	}
}
