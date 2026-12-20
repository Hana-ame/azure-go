package main

// AWS Signature Version 4 request verification for the chatto-compatible S3
// gateway. Supports both header-based Authorization (what the AWS SDKs send
// for API calls) and presigned-query signatures (browser download URLs).
// Adapted from Hana-ame/s3proxy internal/gate/sigv4.go.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	sigV4Algorithm    = "AWS4-HMAC-SHA256"
	sigV4Unsigned     = "UNSIGNED-PAYLOAD"
	sigV4ISO8601Basic = "20060102T150405Z"
	sigV4DateLayout   = "20060102"
	sigV4SkewWindow   = 15 * time.Minute
	sigV4MaxExpires   = 604800 // AWS maximum presigned URL lifetime (7 days)
)

// VerifySigV4Request checks the SigV4 signature on r against a single
// access key / secret key pair. On success it returns the region named in the
// credential scope and true. Every failure path returns ("", false).
func VerifySigV4Request(r *http.Request, accessKey, secretKey string, now time.Time) (string, bool) {
	if strings.TrimSpace(accessKey) == "" || strings.TrimSpace(secretKey) == "" {
		return "", false
	}
	creds := map[string]string{accessKey: secretKey}
	if auth := r.Header.Get("Authorization"); auth != "" {
		return verifySigV4Header(r, auth, creds, now)
	}
	if r.URL.Query().Get("X-Amz-Algorithm") != "" {
		return verifySigV4Query(r, creds, now)
	}
	return "", false
}

// SigV4RequestPayloadHash returns the payload hash the client committed to in
// the signature (header or query form). It is not validated here; callers use
// it to verify the request body when it is a concrete hex digest.
func SigV4RequestPayloadHash(r *http.Request) string {
	if r.Header.Get("Authorization") != "" {
		return strings.TrimSpace(r.Header.Get("X-Amz-Content-Sha256"))
	}
	if v := r.Header.Get("X-Amz-Content-Sha256"); v != "" {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(r.URL.Query().Get("X-Amz-Content-Sha256"))
}

func verifySigV4Header(r *http.Request, auth string, creds map[string]string, now time.Time) (string, bool) {
	parts := strings.SplitN(auth, " ", 2)
	if len(parts) != 2 || parts[0] != sigV4Algorithm {
		return "", false
	}
	fields := map[string]string{}
	for _, kv := range strings.Split(parts[1], ",") {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	credential := fields["Credential"]
	signature := fields["Signature"]
	signedHeaders := fields["SignedHeaders"]
	if credential == "" || signature == "" || signedHeaders == "" {
		return "", false
	}
	if !sigV4HasSignedHeader(signedHeaders, "host") {
		return "", false
	}
	credParts := strings.Split(credential, "/")
	if len(credParts) != 5 || credParts[3] != "s3" || credParts[4] != "aws4_request" {
		return "", false
	}
	ak, date, region, service := credParts[0], credParts[1], credParts[2], credParts[3]
	sk, ok := creds[ak]
	if !ok {
		return "", false
	}
	signingTime, ok := parseSigV4Time(r.Header.Get("X-Amz-Date"))
	if !ok || sigV4AbsDur(now.Sub(signingTime)) > sigV4SkewWindow || date != signingTime.UTC().Format(sigV4DateLayout) {
		return "", false
	}

	canonicalHeaders, ok := buildSigV4CanonicalHeaders(r, signedHeaders)
	if !ok {
		return "", false
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		payloadHash = sigV4Unsigned
	}
	canonical := strings.Join([]string{
		r.Method,
		sigV4CanonicalURI(r.URL),
		sigV4CanonicalQuery(r.URL),
		canonicalHeaders,
		strings.ToLower(signedHeaders),
		payloadHash,
	}, "\n")

	scope := strings.Join([]string{date, region, service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		sigV4Algorithm,
		signingTime.UTC().Format(sigV4ISO8601Basic),
		scope,
		hex.EncodeToString(sigV4SHA256([]byte(canonical))),
	}, "\n")
	expected := SigV4SignatureHex(sk, date, region, service, stringToSign)
	if !hmac.Equal([]byte(expected), []byte(strings.ToLower(signature))) {
		return "", false
	}
	return region, true
}

func verifySigV4Query(r *http.Request, creds map[string]string, now time.Time) (string, bool) {
	q := r.URL.Query()
	if q.Get("X-Amz-Algorithm") != sigV4Algorithm {
		return "", false
	}
	credential := q.Get("X-Amz-Credential")
	signature := q.Get("X-Amz-Signature")
	signedHeaders := q.Get("X-Amz-SignedHeaders")
	dateStr := q.Get("X-Amz-Date")
	expiresStr := q.Get("X-Amz-Expires")
	if credential == "" || signature == "" || signedHeaders == "" || dateStr == "" {
		return "", false
	}
	if !sigV4HasSignedHeader(signedHeaders, "host") {
		return "", false
	}
	credParts := strings.Split(credential, "/")
	if len(credParts) != 5 || credParts[3] != "s3" || credParts[4] != "aws4_request" {
		return "", false
	}
	ak, date, region, service := credParts[0], credParts[1], credParts[2], credParts[3]
	sk, ok := creds[ak]
	if !ok {
		return "", false
	}
	signingTime, err := time.Parse(sigV4ISO8601Basic, dateStr)
	if err != nil || date != signingTime.UTC().Format(sigV4DateLayout) {
		return "", false
	}
	expires, err := strconv.ParseInt(expiresStr, 10, 64)
	if err != nil {
		return "", false
	}
	if expires > sigV4MaxExpires || expires < 1 {
		return "", false
	}
	if now.Before(signingTime.Add(-sigV4SkewWindow)) || now.After(signingTime.Add(time.Duration(expires)*time.Second)) {
		return "", false
	}

	// Canonical query excludes X-Amz-Signature but includes every other
	// query parameter.
	canonical, err := sigV4CanonicalQueryString(r.URL, "X-Amz-Signature")
	if err != nil {
		return "", false
	}
	canonicalHeaders, ok := buildSigV4CanonicalHeaders(r, signedHeaders)
	if !ok {
		return "", false
	}
	payloadHash := sigV4Unsigned
	if v := q.Get("X-Amz-Content-Sha256"); v != "" {
		payloadHash = v
	}
	canonicalRequest := strings.Join([]string{
		r.Method,
		sigV4CanonicalURI(r.URL),
		canonical,
		canonicalHeaders,
		strings.ToLower(signedHeaders),
		payloadHash,
	}, "\n")

	scope := strings.Join([]string{date, region, service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		sigV4Algorithm,
		signingTime.UTC().Format(sigV4ISO8601Basic),
		scope,
		hex.EncodeToString(sigV4SHA256([]byte(canonicalRequest))),
	}, "\n")
	expected := SigV4SignatureHex(sk, date, region, service, stringToSign)
	if !hmac.Equal([]byte(expected), []byte(strings.ToLower(signature))) {
		return "", false
	}
	return region, true
}

func sigV4HasSignedHeader(signedHeaders, target string) bool {
	for _, h := range strings.Split(signedHeaders, ";") {
		if strings.ToLower(strings.TrimSpace(h)) == target {
			return true
		}
	}
	return false
}

func parseSigV4Time(v string) (time.Time, bool) {
	if t, err := time.Parse(sigV4ISO8601Basic, v); err == nil {
		return t, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func sigV4AbsDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// sigV4TrimAll implements AWS SigV4 Trimall: trims leading/trailing whitespace
// and collapses sequential spaces/tabs into a single space.
func sigV4TrimAll(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// buildSigV4CanonicalHeaders renders the canonical header block for the headers
// listed in signedHeaders, reading values from the request.
func buildSigV4CanonicalHeaders(r *http.Request, signedHeaders string) (string, bool) {
	var b strings.Builder
	for _, rawName := range strings.Split(signedHeaders, ";") {
		name := strings.ToLower(strings.TrimSpace(rawName))
		if name == "" {
			continue
		}
		var values []string
		switch name {
		case "host":
			host := r.Host
			if host == "" {
				host = r.URL.Host
			}
			values = []string{sigV4TrimAll(host)}
		case "content-length":
			// Go's server moves Content-Length out of r.Header into
			// r.ContentLength, but the signer may include it in the
			// signed headers.
			values = []string{strconv.FormatInt(r.ContentLength, 10)}
		default:
			h, ok := r.Header[http.CanonicalHeaderKey(name)]
			if !ok {
				return "", false
			}
			values = make([]string, len(h))
			for i, v := range h {
				values[i] = sigV4TrimAll(v)
			}
		}
		b.WriteString(name)
		b.WriteString(":")
		b.WriteString(strings.Join(values, ","))
		b.WriteString("\n")
	}
	return b.String(), true
}

// sigV4CanonicalURI returns the AWS-canonical form of the request path.
func sigV4CanonicalURI(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		return "/"
	}
	return p
}

func sigV4CanonicalQuery(u *url.URL) string {
	s, err := sigV4CanonicalQueryString(u, "")
	if err != nil {
		return ""
	}
	return s
}

func sigV4CanonicalQueryString(u *url.URL, exclude string) (string, error) {
	vals := u.Query()
	if exclude != "" {
		vals.Del(exclude)
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), vals[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, sigV4AWSEncode(k)+"="+sigV4AWSEncode(v))
		}
	}
	return strings.Join(parts, "&"), nil
}

// sigV4AWSEncode percent-encodes per SigV4 rules: unreserved characters and ~
// are left untouched, everything else becomes %XX.
func sigV4AWSEncode(s string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.~"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if strings.IndexByte(unreserved, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func sigV4SHA256(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// SigV4SignatureHex derives the SigV4 signing key and returns the hex
// signature for stringToSign.
func SigV4SignatureHex(sk, date, region, service, stringToSign string) string {
	kDate := sigV4HMACSHA256([]byte("AWS4"+sk), []byte(date))
	kRegion := sigV4HMACSHA256(kDate, []byte(region))
	kService := sigV4HMACSHA256(kRegion, []byte(service))
	kSigning := sigV4HMACSHA256(kService, []byte("aws4_request"))
	return hex.EncodeToString(sigV4HMACSHA256(kSigning, []byte(stringToSign)))
}

func sigV4HMACSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}
