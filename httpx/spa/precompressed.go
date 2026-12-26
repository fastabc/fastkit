package spa

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

// ServePrecompressed serves cleanPath+".gz" directly for gzip clients or streams
// transparent gunzip output. The default AssetLimits apply to this single asset.
func ServePrecompressed(w http.ResponseWriter, r *http.Request, fsys fs.FS, cleanPath string, headers func(http.Header)) bool {
	limits, _ := normalizeLimits(AssetLimits{})
	return servePrecompressed(w, r, fsys, cleanPath, limits, assetMeta{}, false, false, headers)
}

func servePrecompressed(w http.ResponseWriter, r *http.Request, fsys fs.FS, cleanPath string, limits AssetLimits, meta assetMeta, known, enableETag bool, headers func(http.Header)) bool {
	data, err := readAsset(fsys, cleanPath+".gz", limits.MaxFileBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		http.Error(w, "invalid compressed asset", http.StatusInternalServerError)
		return true
	}
	// The startup digest binds cached gzip validation to exact bytes. For
	// dynamic or changed FS data validate the whole compressed stream before
	// committing any response, even for gzip clients and HEAD.
	digest := sha256.Sum256(data)
	expanded := meta.expanded
	if !known || meta.size != int64(len(data)) || digest != meta.digest || expanded < 0 {
		expanded, err = measureGzip(bytes.NewReader(data), limits.MaxDecompressedBytes)
		if err != nil {
			http.Error(w, "invalid compressed asset", http.StatusInternalServerError)
			return true
		}
	}
	if expanded > limits.MaxDecompressedBytes {
		http.Error(w, "invalid compressed asset", http.StatusInternalServerError)
		return true
	}
	w.Header().Add("Vary", "Accept-Encoding")
	if headers != nil {
		headers(w.Header())
	} else if ct := contentTypeForPath(cleanPath); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	useGzip := acceptsGzip(r)
	if enableETag {
		variant := "identity"
		if useGzip {
			variant = "gzip"
		}
		w.Header().Set("ETag", `"`+hex.EncodeToString(digest[:16])+"-"+variant+`"`)
	}
	if useGzip {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.FormatInt(int64(len(data)), 10))
		http.ServeContent(w, r, path.Base(cleanPath), time.Time{}, bytes.NewReader(data))
		return true
	}
	if checkTagPreconditions(w, r) {
		return true
	}
	// Range needs random access. Materialize only a requested identity range,
	// within the already validated expansion bound; ordinary GET streams gzip.
	if r.Header.Get("Range") != "" && r.Method != http.MethodHead {
		plain, err := gunzipBounded(data, expanded)
		if err != nil || int64(len(plain)) != expanded {
			http.Error(w, "invalid compressed asset", http.StatusInternalServerError)
			return true
		}
		http.ServeContent(w, r, path.Base(cleanPath), time.Time{}, bytes.NewReader(plain))
		return true
	}
	w.Header().Set("Content-Length", strconv.FormatInt(expanded, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err == nil {
			_, _ = io.CopyN(w, gr, expanded)
			_ = gr.Close()
		}
	}
	return true
}

func contentTypeForPath(cleanPath string) string {
	switch strings.ToLower(path.Ext(cleanPath)) {
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".html":
		return "text/html; charset=utf-8"
	default:
		if ct := mime.TypeByExtension(path.Ext(cleanPath)); ct != "" {
			return ct
		}
		return "application/octet-stream"
	}
}

func acceptsGzip(r *http.Request) bool {
	for _, hdr := range r.Header.Values("Accept-Encoding") {
		for part := range strings.SplitSeq(hdr, ",") {
			enc, params, _ := strings.Cut(strings.TrimSpace(part), ";")
			if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
				continue
			}
			if !positiveEncodingQuality(params) {
				return false
			}
			return true
		}
	}
	return false
}

// A malformed or repeated q parameter is not evidence that compression is
// acceptable. RFC 9110 qvalues have at most three fractional digits.
func positiveEncodingQuality(params string) bool {
	seen, positive := false, true
	for p := range strings.SplitSeq(params, ";") {
		k, v, hasValue := strings.Cut(strings.TrimSpace(p), "=")
		if !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		if seen || !hasValue {
			return false
		}
		seen = true
		v = strings.TrimSpace(v)
		if len(v) == 0 || len(v) > 5 || v[0] != '0' && v[0] != '1' {
			return false
		}
		positive = v[0] == '1'
		if len(v) > 1 {
			if v[1] != '.' {
				return false
			}
			for _, digit := range v[2:] {
				if digit < '0' || digit > '9' || v[0] == '1' && digit != '0' {
					return false
				}
				if digit != '0' {
					positive = true
				}
			}
		}
	}
	return positive
}
