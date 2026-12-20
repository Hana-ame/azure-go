package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Hana-ame/azure-go/storage"
)

const (
	// chattoS3MaxInputBytes caps the request body of a PutObject. It matches
	// chatto's core.assets.max_upload_size ('25MB' = 25 MiB), which is the
	// largest upload chatto will ever forward to S3.
	chattoS3MaxInputBytes = 25 << 20
	// chattoS3MaxOutputBytes is the size cap of the stored (WebP) object: it
	// must fit p.sda1.dev's 5 MB per-file limit. Images whose first-pass WebP
	// exceeds this are re-encoded with lower libwebp quality steps.
	chattoS3MaxOutputBytes = sda1MaxImageBytes
	// chattoS3MaxUserMetaBytes bounds the total size of x-amz-meta-* values.
	chattoS3MaxUserMetaBytes = 4 << 10
)

var (
	errS3ObjectNotFound   = errors.New("s3 object not found")
	errS3ObjectTooLarge   = errors.New("object exceeds size limit")
	errS3UnsupportedImage = errors.New("only image uploads are accepted")
	errS3MetadataTooLarge = errors.New("object metadata exceeds size limit")
)

// imageTranscoder turns uploaded image bytes into WebP. *webpConverter is the
// production implementation; tests substitute a stub.
type imageTranscoder interface {
	Convert(ctx context.Context, data []byte) ([]byte, error)
}

// imageFitter is implemented by transcoders that can re-encode an image to
// fit a stored-object size cap (adaptive WebP quality). When a transcoder does
// not implement it, PutObject falls back to Convert and rejects oversized
// output with errS3ObjectTooLarge.
type imageFitter interface {
	ConvertToFit(ctx context.Context, data []byte, maxBytes int) ([]byte, error)
}

// ChattoS3Backend stores chatto's S3 bucket on top of p.sda1.dev:
//
//   - every uploaded object must be an image and is stored as WebP. WebP
//     inputs are stored untouched; PNG/JPEG/GIF/BMP/AVIF/HEIC are transcoded
//     with ffmpeg (animated GIF/WebP/AVIF keep their animation).
//   - logical key <key> lives at path "<bucket>/<key>" in the shared paths.db
//     (the same layout the old s3-proxy bucket used) and maps to a p.sda1.dev
//     remote path. Identical stored bytes are uploaded to p.sda1.dev once
//     (MD5 dedup through the SDA1 hash store).
//   - per-object metadata (size, WebP ETag, Last-Modified, x-amz-meta-*) is
//     kept in ObjectMetaStore for GetObject/HeadObject/ListObjectsV2.
//   - Delete is logical: the path mapping and metadata row are removed, the
//     p.sda1.dev object stays (the upstream has no delete API).
type ChattoS3Backend struct {
	bucket     string
	upstream   storage.StorageDriver
	pathStore  storage.PathStore
	hashStore  storage.HashStore
	metaStore  *ObjectMetaStore
	transcoder imageTranscoder
	now        func() time.Time
}

func NewChattoS3Backend(
	bucket string,
	upstream storage.StorageDriver,
	ps *SQLitePathStore,
	hs *SQLiteHashStore,
	meta *ObjectMetaStore,
	conv imageTranscoder,
) *ChattoS3Backend {
	b := &ChattoS3Backend{
		bucket:     bucket,
		upstream:   upstream,
		metaStore:  meta,
		transcoder: conv,
		now:        time.Now,
	}
	if ps != nil {
		b.pathStore = ps
	}
	if hs != nil {
		b.hashStore = hs
	}
	return b
}

func (b *ChattoS3Backend) fullPath(key string) string {
	key = strings.TrimPrefix(key, "/")
	return b.bucket + "/" + key
}

// PutObject validates that data is an image, normalises it to WebP (unless it
// already is WebP), stores it on p.sda1.dev and records the path + metadata.
func (b *ChattoS3Backend) PutObject(ctx context.Context, key string, data []byte, userMeta map[string]string) (*S3ObjectMeta, error) {
	if b.upstream == nil || b.pathStore == nil {
		return nil, errors.New("chatto s3: backend not configured")
	}
	if key == "" || strings.HasPrefix(key, "/") {
		return nil, errors.New("chatto s3: invalid key")
	}
	if len(data) > chattoS3MaxInputBytes {
		return nil, errS3ObjectTooLarge
	}
	if metaSize(userMeta) > chattoS3MaxUserMetaBytes {
		return nil, errS3MetadataTooLarge
	}

	format := sniffImageFormat(data)
	if format == "" {
		return nil, errS3UnsupportedImage
	}

	stored := data
	if format == "webp" && len(data) <= chattoS3MaxOutputBytes {
		// Already an acceptable WebP: stored untouched.
	} else {
		// Non-WebP inputs are transcoded; an oversized WebP is re-encoded
		// down to fit. Both go through ConvertToFit when the transcoder
		// supports adaptive quality.
		if b.transcoder == nil {
			return nil, errors.New("chatto s3: image transcoder not configured")
		}
		var out []byte
		var err error
		if fitter, ok := b.transcoder.(imageFitter); ok {
			out, err = fitter.ConvertToFit(ctx, data, chattoS3MaxOutputBytes)
		} else {
			out, err = b.transcoder.Convert(ctx, data)
		}
		if err != nil {
			if errors.Is(err, ErrImageDecode) {
				return nil, fmt.Errorf("%w: %v", errS3UnsupportedImage, err)
			}
			return nil, err
		}
		if !isWebPBytes(out) {
			return nil, fmt.Errorf("%w: transcoder produced non-webp output", errS3UnsupportedImage)
		}
		stored = out
	}
	if len(stored) > chattoS3MaxOutputBytes {
		return nil, errS3ObjectTooLarge
	}

	sum := md5.Sum(stored)
	md5hex := hex.EncodeToString(sum[:])
	etag := `"` + md5hex + `"`

	path := b.fullPath(key)
	remotePath := ""
	if b.hashStore != nil {
		if existing, err := b.hashStore.Lookup(md5hex); err == nil && existing != "" {
			remotePath = existing
		}
	}
	if remotePath == "" {
		// The upstream derives the stored file extension (and therefore the
		// served Content-Type) from the filename, so ask for a .webp name.
		res, err := b.upstream.Put(path+".webp", "image/webp", bytes.NewReader(stored))
		if err != nil {
			return nil, err
		}
		remotePath = res.Path
		if remotePath == "" {
			remotePath = res.ID
		}
		if remotePath == "" {
			return nil, errors.New("chatto s3: upstream returned empty path")
		}
		if b.hashStore != nil {
			_ = b.hashStore.Store(md5hex, remotePath)
		}
	}
	if err := b.pathStore.Store(path, remotePath); err != nil {
		return nil, fmt.Errorf("chatto s3: store path mapping: %w", err)
	}

	meta := S3ObjectMeta{
		Path:         path,
		Size:         int64(len(stored)),
		ContentType:  "image/webp",
		ETag:         etag,
		LastModified: b.timeNow().Unix(),
		UserMeta:     userMeta,
	}
	if b.metaStore != nil {
		if err := b.metaStore.Put(meta); err != nil {
			return nil, fmt.Errorf("chatto s3: store object meta: %w", err)
		}
	}
	return &meta, nil
}

// GetObject opens the stored bytes for key. The returned metadata always
// carries ContentType image/webp; rows without local metadata (legacy data)
// are synthesised from the upstream response.
func (b *ChattoS3Backend) GetObject(key string) (io.ReadCloser, *S3ObjectMeta, error) {
	if b.upstream == nil || b.pathStore == nil {
		return nil, nil, errors.New("chatto s3: backend not configured")
	}
	path := b.fullPath(key)
	remotePath, err := b.lookupRemote(path)
	if err != nil {
		return nil, nil, err
	}
	body, size, ct, err := b.upstream.Get(remotePath)
	if err != nil {
		if isUpstreamNotFound(err) {
			return nil, nil, errS3ObjectNotFound
		}
		return nil, nil, err
	}
	meta, err := b.lookupMeta(path)
	if err != nil {
		body.Close()
		return nil, nil, err
	}
	if meta == nil {
		meta = &S3ObjectMeta{Path: path, ContentType: ct}
	}
	if meta.Size <= 0 {
		meta.Size = size
	}
	if meta.ContentType == "" {
		meta.ContentType = ct
	}
	return body, meta, nil
}

// HeadObject returns metadata for key without fetching the body.
func (b *ChattoS3Backend) HeadObject(key string) (*S3ObjectMeta, error) {
	if b.upstream == nil || b.pathStore == nil {
		return nil, errors.New("chatto s3: backend not configured")
	}
	path := b.fullPath(key)
	remotePath, err := b.lookupRemote(path)
	if err != nil {
		return nil, err
	}
	meta, err := b.lookupMeta(path)
	if err != nil {
		return nil, err
	}
	if meta != nil {
		return meta, nil
	}
	size, ct, err := b.upstream.Head(remotePath)
	if err != nil {
		if isUpstreamNotFound(err) {
			return nil, errS3ObjectNotFound
		}
		return nil, err
	}
	return &S3ObjectMeta{Path: path, Size: size, ContentType: ct}, nil
}

// DeleteObject removes the logical mapping and metadata row. The p.sda1.dev
// object is left in place (the upstream has no delete API).
func (b *ChattoS3Backend) DeleteObject(key string) error {
	path := b.fullPath(key)
	if b.pathStore != nil {
		if err := b.pathStore.Delete(path); err != nil {
			return err
		}
	}
	if b.metaStore != nil {
		if err := b.metaStore.Delete(path); err != nil {
			return err
		}
	}
	return nil
}

// ListObjects returns every object whose key starts with prefix, ordered by
// key.
func (b *ChattoS3Backend) ListObjects(prefix string) ([]S3ObjectMeta, error) {
	if b.metaStore == nil {
		return nil, errors.New("chatto s3: object meta store not configured")
	}
	return b.metaStore.ListPrefix(b.bucket + "/" + prefix)
}

func (b *ChattoS3Backend) lookupRemote(path string) (string, error) {
	remotePath, err := b.pathStore.Lookup(path)
	if err != nil {
		return "", err
	}
	if remotePath == "" {
		return "", errS3ObjectNotFound
	}
	return remotePath, nil
}

func (b *ChattoS3Backend) lookupMeta(path string) (*S3ObjectMeta, error) {
	if b.metaStore == nil {
		return nil, nil
	}
	return b.metaStore.Get(path)
}

func (b *ChattoS3Backend) timeNow() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

func isUpstreamNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "404") || strings.Contains(msg, "not found")
}

func metaSize(m map[string]string) int {
	total := 0
	for k, v := range m {
		total += len(k) + len(v)
	}
	return total
}
