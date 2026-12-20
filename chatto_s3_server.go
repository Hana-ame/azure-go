package main

// chatto-compatible S3 gateway for the SDA1 (p.sda1.dev) bucket.
//
// Unlike ListenBucket (flat /*key paths + optional Bearer token), this server
// speaks enough of the S3 REST API for chatto's aws-sdk-go-v2 client:
//
//	HEAD /{bucket}                     HeadBucket (200 for the configured bucket, 404 otherwise)
//	PUT  /{bucket}                     CreateBucket (idempotent 200)
//	GET  /{bucket}?list-type=2&...     ListObjectsV2 (prefix, delimiter, max-keys, pagination)
//	PUT  /{bucket}/{key}               PutObject (image-only, stored as WebP; non-image -> 403 AccessDenied)
//	GET  /{bucket}/{key}               GetObject (Range, If-None-Match, response-* overrides)
//	HEAD /{bucket}/{key}               HeadObject
//	DELETE /{bucket}/{key}             DeleteObject (204, logical delete)
//
// Auth is SigV4 (Authorization header or presigned query). Errors use the S3
// XML error format. Responses carry ETag, Last-Modified and x-amz-meta-*
// headers.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const s3XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"

// ChattoS3Server is an http.Handler implementing the chatto-compatible S3
// subset on top of a ChattoS3Backend.
type ChattoS3Server struct {
	backend   *ChattoS3Backend
	bucket    string
	accessKey string
	secretKey string
	now       func() time.Time
}

func NewChattoS3Server(backend *ChattoS3Backend, accessKey, secretKey string) *ChattoS3Server {
	return &ChattoS3Server{
		backend:   backend,
		bucket:    backend.bucket,
		accessKey: accessKey,
		secretKey: secretKey,
		now:       time.Now,
	}
}

// ListenChattoS3 starts the chatto-compatible S3 gateway on addr.
func ListenChattoS3(addr string, backend *ChattoS3Backend, accessKey, secretKey string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           NewChattoS3Server(backend, accessKey, secretKey),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return srv.ListenAndServe()
}

func (s *ChattoS3Server) timeNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *ChattoS3Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	start := time.Now()
	defer func() {
		if r.Method != http.MethodGet && r.Method != http.MethodHead || rec.status >= 400 {
			log.Printf("[ChattoS3] %s %s -> %d (%s)", r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Millisecond))
		}
	}()

	if _, ok := VerifySigV4Request(r, s.accessKey, s.secretKey, s.timeNow()); !ok {
		s.writeError(rec, r, http.StatusForbidden, "AccessDenied", "Access Denied", r.URL.Path)
		return
	}

	raw := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(raw, "/")
	if bucket == "" {
		if r.Method == http.MethodGet {
			s.listBuckets(rec, r)
			return
		}
		s.writeError(rec, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.", r.URL.Path)
		return
	}
	if bucket != s.bucket {
		s.writeError(rec, r, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist.", "/"+bucket)
		return
	}
	if key == "" {
		s.handleBucket(rec, r)
		return
	}

	switch r.Method {
	case http.MethodPut:
		s.putObject(rec, r, key)
	case http.MethodGet:
		s.getObject(rec, r, key)
	case http.MethodHead:
		s.headObject(rec, r, key)
	case http.MethodDelete:
		s.deleteObject(rec, r, key)
	default:
		s.writeError(rec, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.", r.URL.Path)
	}
}

func (s *ChattoS3Server) handleBucket(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodHead:
		// HeadBucket: the single configured bucket always exists.
		w.WriteHeader(http.StatusOK)
	case http.MethodPut:
		// CreateBucket: idempotent, nothing to create.
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Location", "/"+s.bucket)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		s.listObjectsV2(w, r)
	case http.MethodDelete:
		// DeleteBucket: never deletes data; S3 clients expect 204.
		w.WriteHeader(http.StatusNoContent)
	default:
		s.writeError(w, r, http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.", r.URL.Path)
	}
}

func (s *ChattoS3Server) putObject(w http.ResponseWriter, r *http.Request, key string) {
	resource := "/" + s.bucket + "/" + key

	payloadHash := strings.ToLower(SigV4RequestPayloadHash(r))
	verifyDigest := payloadHash != "" && payloadHash != sigV4Unsigned && !strings.HasPrefix(payloadHash, "STREAMING-")
	if verifyDigest && !isHexSHA256(payloadHash) {
		s.writeError(w, r, http.StatusBadRequest, "XAmzContentSHA256Mismatch",
			"The provided 'x-amz-content-sha256' header does not match what was computed.", resource)
		return
	}
	if r.ContentLength > chattoS3MaxInputBytes {
		// Drain moderately oversized bodies so the client can actually read
		// the 413 response instead of hitting a connection reset. Anything
		// larger than the drain bound is cut off with Connection: close.
		const maxDrainBytes = 64 << 20
		if r.ContentLength <= maxDrainBytes {
			_, _ = io.Copy(io.Discard, r.Body)
		} else {
			w.Header().Set("Connection", "close")
		}
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "EntityTooLarge", "Your proposed upload exceeds the maximum allowed size.", resource)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, chattoS3MaxInputBytes+1))
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error(), resource)
		return
	}
	if int64(len(data)) > chattoS3MaxInputBytes {
		s.writeError(w, r, http.StatusRequestEntityTooLarge, "EntityTooLarge", "Your proposed upload exceeds the maximum allowed size.", resource)
		return
	}
	if verifyDigest {
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != payloadHash {
			s.writeError(w, r, http.StatusBadRequest, "XAmzContentSHA256Mismatch",
				"The provided 'x-amz-content-sha256' header does not match what was computed.", resource)
			return
		}
	}

	userMeta := extractAmzUserMeta(r.Header)
	meta, err := s.backend.PutObject(r.Context(), key, data, userMeta)
	if err != nil {
		switch {
		case errors.Is(err, errS3UnsupportedImage):
			// chatto is image-only: anything that is not a decodable image is
			// forbidden (S3 AccessDenied, 403).
			s.writeError(w, r, http.StatusForbidden, "AccessDenied", err.Error(), resource)
		case errors.Is(err, errS3ObjectTooLarge):
			s.writeError(w, r, http.StatusRequestEntityTooLarge, "EntityTooLarge", err.Error(), resource)
		case errors.Is(err, errS3MetadataTooLarge):
			s.writeError(w, r, http.StatusBadRequest, "MetadataTooLarge", err.Error(), resource)
		default:
			s.writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error(), resource)
		}
		return
	}

	w.Header().Set("ETag", meta.ETag)
	w.Header().Set("x-amz-request-id", uuid.NewString())
	w.WriteHeader(http.StatusOK)
}

func (s *ChattoS3Server) getObject(w http.ResponseWriter, r *http.Request, key string) {
	resource := "/" + s.bucket + "/" + key
	body, meta, err := s.backend.GetObject(key)
	if err != nil {
		s.writeBackendError(w, r, err, resource)
		return
	}
	defer body.Close()

	// Conditional GET: If-None-Match matching the stored ETag answers 304.
	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" && etagMatches(inm, meta.ETag) {
		s.setObjectHeaders(w, meta)
		applyResponseOverrides(w, r)
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusNotModified)
		return
	}

	start, length := int64(0), meta.Size
	status := http.StatusOK
	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" && meta.Size > 0 {
		rngStart, rngEnd, valid, unsatisfiable := parseByteRange(rangeHeader, meta.Size)
		if unsatisfiable {
			w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(meta.Size, 10))
			s.writeError(w, r, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable", resource)
			return
		}
		if valid {
			start = rngStart
			length = rngEnd - rngStart + 1
			status = http.StatusPartialContent
		}
	}

	s.setObjectHeaders(w, meta)
	applyResponseOverrides(w, r)
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(start+length-1, 10)+"/"+strconv.FormatInt(meta.Size, 10))
	}
	w.WriteHeader(status)
	if length <= 0 {
		return
	}
	if start > 0 {
		if _, err := io.CopyN(io.Discard, body, start); err != nil {
			log.Printf("[ChattoS3] GET %s: skip to range start failed: %v", resource, err)
			return
		}
	}
	if _, err := io.CopyN(w, body, length); err != nil {
		log.Printf("[ChattoS3] GET %s: stream body failed: %v", resource, err)
	}
}

// etagMatches reports whether an If-None-Match header value matches etag.
func etagMatches(header, etag string) bool {
	if etag == "" {
		return false
	}
	want := strings.Trim(etag, `"`)
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		if p == "*" {
			return true
		}
		p = strings.TrimPrefix(p, "W/")
		if p == etag || strings.Trim(p, `"`) == want {
			return true
		}
	}
	return false
}

// parseByteRange parses a single RFC 7233 byte range ("bytes=A-B", "bytes=A-",
// "bytes=-N"). valid=false with unsatisfiable=false means the header should be
// ignored (malformed or multi-range, like S3 does); unsatisfiable=true means
// the request should be answered with 416 InvalidRange.
func parseByteRange(header string, size int64) (start, end int64, valid, unsatisfiable bool) {
	const prefix = "bytes="
	if !strings.HasPrefix(header, prefix) || size <= 0 {
		return 0, 0, false, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, false, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false, false
	}
	a, b := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	switch {
	case a == "" && b == "":
		return 0, 0, false, false
	case a == "": // suffix range: last N bytes
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil {
			return 0, 0, false, false
		}
		if n <= 0 {
			return 0, 0, false, true
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true, false
	case b == "": // open-ended range
		s, err := strconv.ParseInt(a, 10, 64)
		if err != nil || s < 0 {
			return 0, 0, false, false
		}
		if s >= size {
			return 0, 0, false, true
		}
		return s, size - 1, true, false
	default:
		s, err1 := strconv.ParseInt(a, 10, 64)
		e, err2 := strconv.ParseInt(b, 10, 64)
		if err1 != nil || err2 != nil || s < 0 || e < s {
			return 0, 0, false, false
		}
		if s >= size {
			return 0, 0, false, true
		}
		if e >= size {
			e = size - 1
		}
		return s, e, true, false
	}
}

// applyResponseOverrides applies the presigned-URL response-* query overrides
// that GetObject supports (chatto signs response-cache-control=private,
// no-store on every presigned attachment URL).
func applyResponseOverrides(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	h := w.Header()
	for param, header := range map[string]string{
		"response-cache-control":       "Cache-Control",
		"response-content-disposition": "Content-Disposition",
		"response-content-encoding":    "Content-Encoding",
		"response-content-language":    "Content-Language",
		"response-content-type":        "Content-Type",
		"response-expires":             "Expires",
	} {
		if v := q.Get(param); v != "" {
			h.Set(header, v)
		}
	}
}

func (s *ChattoS3Server) headObject(w http.ResponseWriter, r *http.Request, key string) {
	resource := "/" + s.bucket + "/" + key
	meta, err := s.backend.HeadObject(key)
	if err != nil {
		s.writeBackendError(w, r, err, resource)
		return
	}
	s.setObjectHeaders(w, meta)
	w.WriteHeader(http.StatusOK)
}

func (s *ChattoS3Server) deleteObject(w http.ResponseWriter, r *http.Request, key string) {
	resource := "/" + s.bucket + "/" + key
	if err := s.backend.DeleteObject(key); err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error(), resource)
		return
	}
	w.Header().Set("x-amz-request-id", uuid.NewString())
	w.WriteHeader(http.StatusNoContent)
}

func (s *ChattoS3Server) setObjectHeaders(w http.ResponseWriter, meta *S3ObjectMeta) {
	h := w.Header()
	if meta.ContentType != "" {
		h.Set("Content-Type", meta.ContentType)
	}
	h.Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	if meta.ETag != "" {
		h.Set("ETag", meta.ETag)
	}
	if meta.LastModified > 0 {
		h.Set("Last-Modified", time.Unix(meta.LastModified, 0).UTC().Format(http.TimeFormat))
	}
	h.Set("Accept-Ranges", "bytes")
	for k, v := range meta.UserMeta {
		h.Set("x-amz-meta-"+k, v)
	}
	h.Set("x-amz-request-id", uuid.NewString())
}

func (s *ChattoS3Server) writeBackendError(w http.ResponseWriter, r *http.Request, err error, resource string) {
	if errors.Is(err, errS3ObjectNotFound) {
		s.writeError(w, r, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.", resource)
		return
	}
	s.writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error(), resource)
}

func (s *ChattoS3Server) writeError(w http.ResponseWriter, r *http.Request, status int, code, message, resource string) {
	reqID := uuid.NewString()
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-amz-request-id", reqID)
	if r != nil && r.Method == http.MethodHead {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(status)
	payload, err := xml.Marshal(S3ErrorResponse{
		Code:      code,
		Message:   message,
		Resource:  resource,
		RequestID: reqID,
	})
	if err != nil {
		return
	}
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(payload)
}

// ---- ListObjectsV2 ----

type listBucketResult struct {
	XMLName               xml.Name       `xml:"ListBucketResult"`
	Xmlns                 string         `xml:"xmlns,attr"`
	Name                  string         `xml:"Name"`
	Prefix                string         `xml:"Prefix"`
	KeyCount              int            `xml:"KeyCount"`
	MaxKeys               int            `xml:"MaxKeys"`
	Delimiter             string         `xml:"Delimiter,omitempty"`
	IsTruncated           bool           `xml:"IsTruncated"`
	ContinuationToken     string         `xml:"ContinuationToken,omitempty"`
	NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
	StartAfter            string         `xml:"StartAfter,omitempty"`
	Contents              []listObject   `xml:"Contents"`
	CommonPrefixes        []commonPrefix `xml:"CommonPrefixes"`
}

type listObject struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

type commonPrefix struct {
	Prefix string `xml:"Prefix"`
}

type listEntry struct {
	name string
	obj  *S3ObjectMeta // nil for a common prefix
}

func (s *ChattoS3Server) listObjectsV2(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	startAfter := q.Get("start-after")
	token := q.Get("continuation-token")

	maxKeys := 1000
	if v := q.Get("max-keys"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			s.writeError(w, r, http.StatusBadRequest, "InvalidArgument", "Invalid max-keys", r.URL.Path)
			return
		}
		if n < maxKeys {
			maxKeys = n
		}
	}

	metas, err := s.backend.ListObjects(prefix)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "InternalError", err.Error(), r.URL.Path)
		return
	}

	bucketPrefix := s.bucket + "/"
	var entries []listEntry
	seenPrefix := map[string]bool{}
	for i := range metas {
		key := strings.TrimPrefix(metas[i].Path, bucketPrefix)
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if delimiter != "" {
			rest := key[len(prefix):]
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				cp := prefix + rest[:idx+len(delimiter)]
				if !seenPrefix[cp] {
					seenPrefix[cp] = true
					entries = append(entries, listEntry{name: cp})
				}
				continue
			}
		}
		m := metas[i]
		entries = append(entries, listEntry{name: key, obj: &m})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })

	startKey := startAfter
	if token != "" {
		decoded, err := base64.StdEncoding.DecodeString(token)
		if err != nil {
			s.writeError(w, r, http.StatusBadRequest, "InvalidArgument", "The continuation token provided is incorrect", r.URL.Path)
			return
		}
		startKey = string(decoded)
	}

	res := listBucketResult{
		Xmlns:             s3XMLNS,
		Name:              s.bucket,
		Prefix:            prefix,
		MaxKeys:           maxKeys,
		Delimiter:         delimiter,
		ContinuationToken: token,
		StartAfter:        startAfter,
	}
	if maxKeys > 0 {
		var page []listEntry
		truncated := false
		for _, e := range entries {
			if startKey != "" && e.name <= startKey {
				continue
			}
			if len(page) >= maxKeys {
				truncated = true
				break
			}
			page = append(page, e)
		}
		for _, e := range page {
			if e.obj == nil {
				res.CommonPrefixes = append(res.CommonPrefixes, commonPrefix{Prefix: e.name})
				continue
			}
			res.Contents = append(res.Contents, listObject{
				Key:          e.name,
				LastModified: time.Unix(e.obj.LastModified, 0).UTC().Format("2006-01-02T15:04:05.000Z"),
				ETag:         e.obj.ETag,
				Size:         e.obj.Size,
				StorageClass: "STANDARD",
			})
		}
		res.IsTruncated = truncated
		if truncated && len(page) > 0 {
			res.NextContinuationToken = base64.StdEncoding.EncodeToString([]byte(page[len(page)-1].name))
		}
	}
	res.KeyCount = len(res.Contents) + len(res.CommonPrefixes)

	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-amz-request-id", uuid.NewString())
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	_ = enc.Encode(res)
}

// ---- ListBuckets (GET /) ----

type listAllMyBucketsResult struct {
	XMLName xml.Name        `xml:"ListAllMyBucketsResult"`
	Xmlns   string          `xml:"xmlns,attr"`
	Owner   bucketOwner     `xml:"Owner"`
	Buckets bucketContainer `xml:"Buckets"`
}

type bucketOwner struct {
	ID          string `xml:"ID"`
	DisplayName string `xml:"DisplayName"`
}

type bucketContainer struct {
	Bucket []bucketEntry `xml:"Bucket"`
}

type bucketEntry struct {
	Name         string `xml:"Name"`
	CreationDate string `xml:"CreationDate"`
}

func (s *ChattoS3Server) listBuckets(w http.ResponseWriter, r *http.Request) {
	res := listAllMyBucketsResult{
		Xmlns: s3XMLNS,
		Owner: bucketOwner{ID: "azure-go", DisplayName: "azure-go"},
		Buckets: bucketContainer{Bucket: []bucketEntry{{
			Name:         s.bucket,
			CreationDate: time.Unix(0, 0).UTC().Format("2006-01-02T15:04:05.000Z"),
		}}},
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml.Header))
	_ = xml.NewEncoder(w).Encode(res)
}

// ---- helpers ----

func extractAmzUserMeta(h http.Header) map[string]string {
	var out map[string]string
	for name, values := range h {
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, "x-amz-meta-") {
			continue
		}
		suffix := strings.TrimPrefix(lower, "x-amz-meta-")
		if suffix == "" || len(values) == 0 {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[suffix] = strings.Join(values, ",")
	}
	return out
}

func isHexSHA256(v string) bool {
	if len(v) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil
}

// statusRecorder captures the response status code for request logging.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(p)
}
