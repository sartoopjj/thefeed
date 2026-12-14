package web

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

// Bind a resumed response to the verified digest of this cached representation.
func serveCachedTelAttachment(w http.ResponseWriter, r *http.Request, hit *telAttachmentReader) {
	defer hit.Close()
	tag := fmt.Sprintf(`"%x"`, hit.digest)
	serveTelAttachmentRange(w, r, hit.reader, &hit.info, tag)
}

func serveTelAttachmentRange(w http.ResponseWriter, r *http.Request, src io.Reader, info *tgbridge.Attachment, tag string) {
	w.Header().Set("ETag", tag)
	w.Header().Set("Accept-Ranges", "bytes")
	start := int64(0)
	status := http.StatusOK
	rangeHeader := r.Header.Get("Range")
	ifRange := r.Header.Get("If-Range")
	if rangeHeader != "" && (ifRange == "" || ifRange == tag) {
		offset, ok := strings.CutPrefix(rangeHeader, "bytes=")
		number, tail := strings.CutSuffix(offset, "-")
		n, err := strconv.ParseUint(number, 10, 63)
		if !ok || !tail || err != nil || int64(n) >= info.Size {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start = int64(n)
		if _, err := io.CopyN(io.Discard, src, start); err != nil {
			http.Error(w, "could not read cached attachment", http.StatusInternalServerError)
			return
		}
		status = http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, info.Size-1, info.Size))
	}
	out := beginTelAttachmentResponse(w, info, info.Size-start, status)
	if _, err := io.CopyN(out, src, info.Size-start); err != nil {
		panic(http.ErrAbortHandler)
	}
}
