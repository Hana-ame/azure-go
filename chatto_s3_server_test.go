package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	chattoTestAK = "chatto-access-key"
	chattoTestSK = "chatto-secret-key"
)

// stubWebPConverter mimics webpConverter deterministically without ffmpeg.
type stubWebPConverter struct {
	calls     int
	fitCalls  int
	lastInput []byte
	out       []byte // when set, returned verbatim (must start with a WebP header)
	fitOut    []byte // when set, returned verbatim by ConvertToFit
	err       error
}

func (c *stubWebPConverter) Convert(_ context.Context, data []byte) ([]byte, error) {
	c.calls++
	c.lastInput = append([]byte(nil), data...)
	if c.err != nil {
		return nil, c.err
	}
	if c.out != nil {
		return c.out, nil
	}
	sum := md5.Sum(data)
	out := []byte("RIFF\x00\x00\x00\x00WEBP")
	out = append(out, []byte("STUB"+hex.EncodeToString(sum[:]))...)
	return out, nil
}

func (c *stubWebPConverter) ConvertToFit(ctx context.Context, data []byte, _ int) ([]byte, error) {
	c.fitCalls++
	if c.fitOut != nil {
		return c.fitOut, nil
	}
	return c.Convert(ctx, data)
}

func newTestChattoS3(t *testing.T) (*ChattoS3Server, *fakeSDA1Upstream, *SQLitePathStore, *ObjectMetaStore, *stubWebPConverter) {
	t.Helper()
	dir := t.TempDir()
	ps, err := NewSQLitePathStore(filepath.Join(dir, "paths.db"))
	if err != nil {
		t.Fatal(err)
	}
	hs, err := NewSQLiteHashStore(filepath.Join(dir, "sda1_hashes.db"))
	if err != nil {
		t.Fatal(err)
	}
	ms, err := NewObjectMetaStore(filepath.Join(dir, "sda1_meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	up := &fakeSDA1Upstream{stored: map[string][]byte{}}
	conv := &stubWebPConverter{}
	backend := NewChattoS3Backend("chatto", up, ps, hs, ms, conv)
	return NewChattoS3Server(backend, chattoTestAK, chattoTestSK), up, ps, ms, conv
}

// newChattoS3Client builds an aws-sdk-go-v2 S3 client with the same options
// chatto's cli/internal/core/s3.go uses.
func newChattoS3Client(endpoint, ak, sk string) *s3.Client {
	cfg := aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(ak, sk, ""),
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})
}

func requireAPIError(t *testing.T, err error, wantCode string, wantStatus int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %s, got nil", wantCode)
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected smithy.APIError, got %T: %v", err, err)
	}
	if apiErr.ErrorCode() != wantCode {
		t.Fatalf("error code = %q, want %q (err=%v)", apiErr.ErrorCode(), wantCode, err)
	}
	if wantStatus != 0 {
		var respErr *smithyhttp.ResponseError
		if !errors.As(err, &respErr) {
			t.Fatalf("expected smithyhttp.ResponseError, got %T: %v", err, err)
		}
		if respErr.HTTPStatusCode() != wantStatus {
			t.Fatalf("http status = %d, want %d", respErr.HTTPStatusCode(), wantStatus)
		}
	}
}

func TestChattoS3_SDKCompatibility(t *testing.T) {
	srv, up, ps, _, conv := newTestChattoS3(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ctx := context.Background()
	client := newChattoS3Client(ts.URL, chattoTestAK, chattoTestSK)

	// ---- bucket-level ----
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("chatto")}); err != nil {
		t.Fatalf("HeadBucket: %v", err)
	}
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("chatto")}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	_, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("other")})
	// HEAD responses carry no XML body, so the SDK reports the generic
	// NotFound code with HTTP 404 — which is exactly what chatto's
	// isNoSuchBucketError treats as "bucket missing".
	requireAPIError(t, err, "NotFound", http.StatusNotFound)

	// ---- PutObject: PNG is sniffed, transcoded to WebP, stored under chatto/<key> ----
	pngData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1, 2, 3, 4}
	putOut, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String("chatto"),
		Key:           aws.String("attachments/A111"),
		Body:          bytes.NewReader(pngData),
		ContentLength: aws.Int64(int64(len(pngData))),
		ContentType:   aws.String("image/png"),
		Metadata:      map[string]string{"foo": "bar"},
	})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if up.puts != 1 {
		t.Fatalf("upstream puts = %d, want 1", up.puts)
	}
	if conv.calls != 1 || !bytes.Equal(conv.lastInput, pngData) {
		t.Fatalf("transcoder calls=%d lastInputMatch=%v", conv.calls, bytes.Equal(conv.lastInput, pngData))
	}
	if up.lastCT != "image/webp" {
		t.Fatalf("upstream content type = %q, want image/webp", up.lastCT)
	}
	if remote, _ := ps.Lookup("chatto/attachments/A111"); remote == "" {
		t.Fatalf("expected paths.db mapping for chatto/attachments/A111")
	}
	stored := up.stored["17/obj-1.png"]
	md5sum := md5.Sum(stored)
	wantETag := `"` + hex.EncodeToString(md5sum[:]) + `"`
	if aws.ToString(putOut.ETag) != wantETag {
		t.Fatalf("PutObject ETag = %q, want %q", aws.ToString(putOut.ETag), wantETag)
	}

	// ---- GetObject: exact stored bytes, image/webp, ETag, Last-Modified, metadata ----
	getOut, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("chatto"), Key: aws.String("attachments/A111")})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	body, _ := io.ReadAll(getOut.Body)
	getOut.Body.Close()
	if !bytes.Equal(body, stored) {
		t.Fatalf("GetObject body mismatch: got %d bytes, want %d", len(body), len(stored))
	}
	if aws.ToString(getOut.ContentType) != "image/webp" {
		t.Fatalf("GetObject ContentType = %q, want image/webp", aws.ToString(getOut.ContentType))
	}
	if aws.ToString(getOut.ETag) != wantETag {
		t.Fatalf("GetObject ETag = %q, want %q", aws.ToString(getOut.ETag), wantETag)
	}
	if getOut.LastModified == nil || time.Since(*getOut.LastModified) > time.Minute {
		t.Fatalf("GetObject LastModified = %v", getOut.LastModified)
	}
	if getOut.Metadata["foo"] != "bar" {
		t.Fatalf("GetObject Metadata = %v, want foo=bar", getOut.Metadata)
	}

	// ---- HeadObject ----
	headOut, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("chatto"), Key: aws.String("attachments/A111")})
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if headOut.ContentLength == nil || *headOut.ContentLength != int64(len(stored)) {
		t.Fatalf("HeadObject ContentLength = %v, want %d", headOut.ContentLength, len(stored))
	}
	if aws.ToString(headOut.ContentType) != "image/webp" {
		t.Fatalf("HeadObject ContentType = %q", aws.ToString(headOut.ContentType))
	}

	// ---- identical bytes at another key: md5 dedup, no second upstream upload ----
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("chatto"), Key: aws.String("attachments/A222"),
		Body: bytes.NewReader(pngData), ContentLength: aws.Int64(int64(len(pngData))),
	}); err != nil {
		t.Fatalf("PutObject duplicate: %v", err)
	}
	if up.puts != 1 {
		t.Fatalf("dedup failed: upstream puts = %d, want 1", up.puts)
	}

	// ---- already-WebP upload is stored untouched (no transcoding) ----
	webpData := []byte("RIFF\x10\x00\x00\x00WEBPnative-webp-body")
	callsBefore := conv.calls
	putOut, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("chatto"), Key: aws.String("attachments/A333"),
		Body: bytes.NewReader(webpData), ContentLength: aws.Int64(int64(len(webpData))),
		ContentType: aws.String("image/webp"),
	})
	if err != nil {
		t.Fatalf("PutObject webp: %v", err)
	}
	if conv.calls != callsBefore {
		t.Fatalf("webp upload must not be transcoded (calls %d -> %d)", callsBefore, conv.calls)
	}
	if up.stored["17/obj-2.png"] == nil || !bytes.Equal(up.stored["17/obj-2.png"], webpData) {
		t.Fatalf("webp upload bytes were altered")
	}
	_ = putOut

	// ---- AVIF upload is accepted and transcoded ----
	avifData := []byte{0x00, 0x00, 0x00, 0x1c, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f', 0, 0, 0, 0}
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("chatto"), Key: aws.String("attachments/A444"),
		Body: bytes.NewReader(avifData), ContentLength: aws.Int64(int64(len(avifData))),
		ContentType: aws.String("image/avif"),
	}); err != nil {
		t.Fatalf("PutObject avif: %v", err)
	}
	if conv.calls != callsBefore+1 {
		t.Fatalf("avif upload should be transcoded, calls=%d", conv.calls)
	}

	// ---- non-image upload is forbidden (403 AccessDenied) and never reaches upstream ----
	putsBefore := up.puts
	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("chatto"), Key: aws.String("attachments/evil.mp4"),
		Body: bytes.NewReader([]byte("this is not an image")), ContentLength: aws.Int64(20),
		ContentType: aws.String("video/mp4"),
	})
	requireAPIError(t, err, "AccessDenied", http.StatusForbidden)
	if up.puts != putsBefore {
		t.Fatalf("rejected upload reached upstream")
	}

	// ---- ListObjectsV2: prefix + delimiter + pagination ----
	listOut, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String("chatto"), Prefix: aws.String("attachments/"),
	})
	if err != nil {
		t.Fatalf("ListObjectsV2: %v", err)
	}
	if len(listOut.Contents) != 4 {
		t.Fatalf("ListObjectsV2 contents = %d, want 4: %v", len(listOut.Contents), keysOf(listOut.Contents))
	}
	if aws.ToInt32(listOut.KeyCount) != 4 {
		t.Fatalf("KeyCount = %d, want 4", aws.ToInt32(listOut.KeyCount))
	}

	// insert a second top-level "directory" for delimiter testing
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("chatto"), Key: aws.String("instance/logo"),
		Body: bytes.NewReader(pngData), ContentLength: aws.Int64(int64(len(pngData))),
	}); err != nil {
		t.Fatalf("PutObject instance/logo: %v", err)
	}
	delimOut, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String("chatto"), Delimiter: aws.String("/"),
	})
	if err != nil {
		t.Fatalf("ListObjectsV2 delimiter: %v", err)
	}
	if len(delimOut.CommonPrefixes) != 2 || len(delimOut.Contents) != 0 {
		t.Fatalf("delimiter listing: commonPrefixes=%d contents=%d", len(delimOut.CommonPrefixes), len(delimOut.Contents))
	}

	// paginate 5 objects with MaxKeys=2
	paginator := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: aws.String("chatto"), MaxKeys: aws.Int32(2),
	})
	var paged []string
	pages := 0
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			t.Fatalf("paginator page %d: %v", pages, err)
		}
		pages++
		for _, c := range page.Contents {
			paged = append(paged, aws.ToString(c.Key))
		}
	}
	if len(paged) != 5 {
		t.Fatalf("paginated keys = %v, want 5", paged)
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3", pages)
	}

	// ---- presigned GET URL (header-less browser download) ----
	presigner := s3.NewPresignClient(client)
	presigned, err := presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket:               aws.String("chatto"),
		Key:                  aws.String("attachments/A111"),
		ResponseCacheControl: aws.String("private, no-store"),
	}, s3.WithPresignExpires(5*time.Minute))
	if err != nil {
		t.Fatalf("PresignGetObject: %v", err)
	}
	resp, err := http.Get(presigned.URL)
	if err != nil {
		t.Fatalf("presigned GET: %v", err)
	}
	presignedBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(presignedBody, stored) {
		t.Fatalf("presigned GET status=%d len=%d want 200 len=%d", resp.StatusCode, len(presignedBody), len(stored))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/webp" {
		t.Fatalf("presigned GET Content-Type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("presigned GET Cache-Control = %q, want private, no-store", cc)
	}
	// tampered signature must be rejected
	tampered := strings.Replace(presigned.URL, "X-Amz-Signature=", "X-Amz-Signature=0", 1)
	resp2, err := http.Get(tampered)
	if err != nil {
		t.Fatalf("tampered GET: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("tampered presigned GET status = %d, want 403", resp2.StatusCode)
	}

	// ---- missing key: NoSuchKey (GET) / 404 (HEAD) ----
	_, err = client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("chatto"), Key: aws.String("attachments/missing")})
	requireAPIError(t, err, "NoSuchKey", http.StatusNotFound)
	_, err = client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("chatto"), Key: aws.String("attachments/missing")})
	if err == nil {
		t.Fatalf("HeadObject missing key: expected error")
	}
	var respErr *smithyhttp.ResponseError
	if !errors.As(err, &respErr) || respErr.HTTPStatusCode() != http.StatusNotFound {
		t.Fatalf("HeadObject missing key err = %v", err)
	}

	// ---- wrong credentials ----
	badClient := newChattoS3Client(ts.URL, chattoTestAK, "wrong-secret")
	_, err = badClient.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("chatto")})
	// Body-less HEAD response: SDK reports the generic Forbidden code for 403.
	requireAPIError(t, err, "Forbidden", http.StatusForbidden)
	anonResp, err := http.Get(ts.URL + "/chatto/attachments/A111")
	if err != nil {
		t.Fatal(err)
	}
	anonResp.Body.Close()
	if anonResp.StatusCode != http.StatusForbidden {
		t.Fatalf("anonymous GET status = %d, want 403", anonResp.StatusCode)
	}

	// ---- DeleteObject: 204, then 404, p.sda1.dev object stays ----
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("chatto"), Key: aws.String("attachments/A111")}); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	_, err = client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("chatto"), Key: aws.String("attachments/A111")})
	requireAPIError(t, err, "NoSuchKey", http.StatusNotFound)
	if len(up.stored) == 0 {
		t.Fatalf("logical delete must not touch the upstream object")
	}
	// deleting a missing key is not an error in S3
	if _, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("chatto"), Key: aws.String("attachments/missing")}); err != nil {
		t.Fatalf("DeleteObject missing: %v", err)
	}
}

func keysOf(objs []types.Object) []string {
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		out = append(out, aws.ToString(o.Key))
	}
	return out
}

func TestChattoS3_SizeLimits(t *testing.T) {
	t.Run("input over 25MiB rejected with 413", func(t *testing.T) {
		srv, up, _, _, _ := newTestChattoS3(t)
		ts := httptest.NewServer(srv)
		defer ts.Close()
		client := newChattoS3Client(ts.URL, chattoTestAK, chattoTestSK)

		big := make([]byte, chattoS3MaxInputBytes+1)
		copy(big, []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A})
		_, err := client.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String("chatto"), Key: aws.String("attachments/big"),
			Body: bytes.NewReader(big), ContentLength: aws.Int64(int64(len(big))),
		})
		requireAPIError(t, err, "EntityTooLarge", http.StatusRequestEntityTooLarge)
		if up.puts != 0 {
			t.Fatalf("oversize upload reached upstream")
		}
	})

	t.Run("stored webp over 5MiB rejected with 413 when quality ladder cannot fit", func(t *testing.T) {
		srv, up, _, _, conv := newTestChattoS3(t)
		out := append([]byte("RIFF\x00\x00\x00\x00WEBP"), make([]byte, chattoS3MaxOutputBytes)...)
		conv.out = out
		conv.fitOut = out
		ts := httptest.NewServer(srv)
		defer ts.Close()
		client := newChattoS3Client(ts.URL, chattoTestAK, chattoTestSK)

		pngData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1}
		_, err := client.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String("chatto"), Key: aws.String("attachments/tooheavy"),
			Body: bytes.NewReader(pngData), ContentLength: aws.Int64(int64(len(pngData))),
		})
		requireAPIError(t, err, "EntityTooLarge", http.StatusRequestEntityTooLarge)
		if conv.fitCalls != 1 {
			t.Fatalf("ConvertToFit calls = %d, want 1", conv.fitCalls)
		}
		if up.puts != 0 {
			t.Fatalf("oversize output reached upstream")
		}
	})

	t.Run("oversize first pass is re-encoded down to fit", func(t *testing.T) {
		srv, up, ps, _, conv := newTestChattoS3(t)
		conv.out = append([]byte("RIFF\x00\x00\x00\x00WEBP"), make([]byte, chattoS3MaxOutputBytes)...) // q85 too big
		fitted := []byte("RIFF\x10\x00\x00\x00WEBPsmaller-webp-body")
		conv.fitOut = fitted
		ts := httptest.NewServer(srv)
		defer ts.Close()
		client := newChattoS3Client(ts.URL, chattoTestAK, chattoTestSK)

		pngData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1}
		if _, err := client.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String("chatto"), Key: aws.String("attachments/fit"),
			Body: bytes.NewReader(pngData), ContentLength: aws.Int64(int64(len(pngData))),
		}); err != nil {
			t.Fatalf("PutObject fit: %v", err)
		}
		if conv.fitCalls != 1 || conv.calls != 0 {
			t.Fatalf("fitCalls=%d calls=%d, want 1/0", conv.fitCalls, conv.calls)
		}
		if up.puts != 1 || !bytes.Equal(up.stored["17/obj-1.png"], fitted) {
			t.Fatalf("fitted webp was not uploaded (puts=%d)", up.puts)
		}
		if remote, _ := ps.Lookup("chatto/attachments/fit"); remote == "" {
			t.Fatalf("missing paths.db row for fitted upload")
		}
	})

	t.Run("undecodable image is forbidden (403)", func(t *testing.T) {
		srv, up, _, _, conv := newTestChattoS3(t)
		conv.err = ErrImageDecode
		ts := httptest.NewServer(srv)
		defer ts.Close()
		client := newChattoS3Client(ts.URL, chattoTestAK, chattoTestSK)

		pngData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 1}
		_, err := client.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String("chatto"), Key: aws.String("attachments/broken"),
			Body: bytes.NewReader(pngData), ContentLength: aws.Int64(int64(len(pngData))),
		})
		requireAPIError(t, err, "AccessDenied", http.StatusForbidden)
		if up.puts != 0 {
			t.Fatalf("undecodable upload reached upstream")
		}
	})
}

func TestChattoS3_RangeAndConditional(t *testing.T) {
	srv, _, _, _, _ := newTestChattoS3(t)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ctx := context.Background()
	client := newChattoS3Client(ts.URL, chattoTestAK, chattoTestSK)

	pngData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 9, 8, 7}
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("chatto"), Key: aws.String("attachments/range"),
		Body: bytes.NewReader(pngData), ContentLength: aws.Int64(int64(len(pngData))),
	}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	getOut, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("chatto"), Key: aws.String("attachments/range")})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	stored, _ := io.ReadAll(getOut.Body)
	getOut.Body.Close()
	etag := aws.ToString(getOut.ETag)

	presigner := s3.NewPresignClient(client)
	presigned, err := presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket:               aws.String("chatto"),
		Key:                  aws.String("attachments/range"),
		ResponseCacheControl: aws.String("private, no-store"),
	}, s3.WithPresignExpires(5*time.Minute))
	if err != nil {
		t.Fatalf("PresignGetObject: %v", err)
	}
	do := func(hdr map[string]string) (*http.Response, []byte) {
		req, err := http.NewRequest(http.MethodGet, presigned.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}

	// full presigned GET: Cache-Control override + full body
	resp, body := do(nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, stored) {
		t.Fatalf("presigned GET status=%d len=%d", resp.StatusCode, len(body))
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}

	// prefix range
	resp, body = do(map[string]string{"Range": "bytes=0-3"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, stored[:4]) {
		t.Fatalf("prefix range status=%d body=%q", resp.StatusCode, body)
	}
	if cr := resp.Header.Get("Content-Range"); cr != fmt.Sprintf("bytes 0-3/%d", len(stored)) {
		t.Fatalf("prefix range Content-Range = %q", cr)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "4" {
		t.Fatalf("prefix range Content-Length = %q", cl)
	}

	// suffix range
	resp, body = do(map[string]string{"Range": "bytes=-4"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, stored[len(stored)-4:]) {
		t.Fatalf("suffix range status=%d body=%q", resp.StatusCode, body)
	}

	// open-ended range
	resp, body = do(map[string]string{"Range": "bytes=5-"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, stored[5:]) {
		t.Fatalf("open-ended range status=%d body=%q", resp.StatusCode, body)
	}

	// unsatisfiable range -> 416 InvalidRange
	resp, body = do(map[string]string{"Range": fmt.Sprintf("bytes=%d-", len(stored))})
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable || !strings.Contains(string(body), "InvalidRange") {
		t.Fatalf("unsatisfiable range status=%d body=%q", resp.StatusCode, body)
	}
	if cr := resp.Header.Get("Content-Range"); cr != fmt.Sprintf("bytes */%d", len(stored)) {
		t.Fatalf("unsatisfiable range Content-Range = %q", cr)
	}

	// multi-range is ignored (S3 serves the whole object)
	resp, body = do(map[string]string{"Range": "bytes=0-1,3-4"})
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, stored) {
		t.Fatalf("multi-range status=%d len=%d", resp.StatusCode, len(body))
	}

	// If-None-Match matching the stored ETag -> 304
	resp, _ = do(map[string]string{"If-None-Match": etag})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match status=%d, want 304", resp.StatusCode)
	}
}

func TestSniffImageFormat(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"png", []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, "png"},
		{"jpeg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0}, "jpeg"},
		{"webp", []byte("RIFF\x00\x00\x00\x00WEBP"), "webp"},
		{"gif", []byte("GIF89a\x01\x00"), "gif"},
		{"bmp", []byte("BM" + strings.Repeat("\x00", 24)), "bmp"},
		{"avif", []byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00"), "avif"},
		{"avif avis", []byte("\x00\x00\x00\x1cftypavis\x00\x00\x00\x00"), "avif"},
		{"heic", []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00"), "heic"},
		{"mp4", []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00"), ""},
		{"m4a", []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00"), ""},
		{"text", []byte("hello world, not an image"), ""},
		{"empty", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sniffImageFormat(tc.data); got != tc.want {
				t.Fatalf("sniffImageFormat(%q) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestWebPConverter_RealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available in PATH")
	}
	conv := newWebPConverter("")
	ctx := context.Background()

	// static PNG (with alpha)
	img := image.NewNRGBA(image.Rect(0, 0, 40, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 40; x++ {
			img.Set(x, y, color.NRGBA{R: uint8(x * 6), G: uint8(y * 10), B: 200, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	webpOut, err := conv.Convert(ctx, pngBuf.Bytes())
	if err != nil {
		t.Fatalf("convert png: %v", err)
	}
	if !isWebPBytes(webpOut) {
		t.Fatalf("png output is not webp (%d bytes)", len(webpOut))
	}
	if bytes.Contains(webpOut, []byte("ANIM")) {
		t.Fatalf("static png produced an animated webp")
	}
	// ConvertToFit returns a WebP that respects the requested cap.
	fitOut, err := conv.ConvertToFit(ctx, pngBuf.Bytes(), len(webpOut))
	if err != nil || !isWebPBytes(fitOut) || len(fitOut) > len(webpOut) {
		t.Fatalf("ConvertToFit: err=%v len=%d cap=%d", err, len(fitOut), len(webpOut))
	}

	// animated GIF (2 frames) keeps its animation as WebP
	pal := color.Palette{color.Black, color.RGBA{R: 255, A: 255}}
	frame1 := image.NewPaletted(image.Rect(0, 0, 20, 20), pal)
	frame2 := image.NewPaletted(image.Rect(0, 0, 20, 20), pal)
	for i := range frame2.Pix {
		frame2.Pix[i] = 1
	}
	var gifBuf bytes.Buffer
	if err := gif.EncodeAll(&gifBuf, &gif.GIF{
		Image:     []*image.Paletted{frame1, frame2},
		Delay:     []int{10, 10},
		LoopCount: 0,
	}); err != nil {
		t.Fatal(err)
	}
	animOut, err := conv.Convert(ctx, gifBuf.Bytes())
	if err != nil {
		t.Fatalf("convert gif: %v", err)
	}
	if !isWebPBytes(animOut) {
		t.Fatalf("gif output is not webp (%d bytes)", len(animOut))
	}
	if !bytes.Contains(animOut, []byte("ANIM")) || bytes.Count(animOut, []byte("ANMF")) < 2 {
		t.Fatalf("gif output lost its animation (ANIM=%v ANMF=%d)", bytes.Contains(animOut, []byte("ANIM")), bytes.Count(animOut, []byte("ANMF")))
	}
}
