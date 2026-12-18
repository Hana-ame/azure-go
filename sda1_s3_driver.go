package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/Hana-ame/azure-go/psda1proxy"
	"github.com/Hana-ame/azure-go/storage"
)

const sda1MaxImageBytes = 5 << 20 // p.sda1.dev 5 MB limit

var (
	errKeyNotFound = errors.New("not found")
	errFileTooBig  = errors.New("image exceeds 5MB limit")
)

var sda1FormatToMIME = map[string]string{
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"webp": "image/webp",
	"gif":  "image/gif",
	"bmp":  "image/bmp",
}

// Sda1DBDriver wraps p_sda1_dev with image-only magic-byte validation,
// SQLite path mapping (S3 logical path -> p.sda1.dev remote path), and
// optional pre-upload MD5 deduplication.
//
// Because p.sda1.dev has no delete API, Delete only removes the mapping from
// pathStore (logical deletion so subsequent GET/HEAD return 404).
type Sda1DBDriver struct {
	upstream  storage.StorageDriver
	pathStore storage.PathStore
	hashStore storage.HashStore
}

func NewSda1DBDriver(upstream storage.StorageDriver, ps storage.PathStore, hs storage.HashStore) *Sda1DBDriver {
	return &Sda1DBDriver{
		upstream:  upstream,
		pathStore: ps,
		hashStore: hs,
	}
}

func (d *Sda1DBDriver) Put(path, contentType string, body io.Reader) (*storage.PutResult, error) {
	if d.upstream == nil {
		return nil, errors.New("sda1 s3: upstream driver is required")
	}
	if d.pathStore == nil {
		return nil, errors.New("sda1 s3: pathStore is required")
	}
	if path == "" {
		return nil, errors.New("sda1 s3: path is required")
	}

	// Sniff the first 16 bytes for magic-byte validation before reading the rest.
	head := make([]byte, 16)
	n, err := io.ReadFull(body, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, fmt.Errorf("sda1 s3 read header: %w", err)
	}
	head = head[:n]

	format, ok := psda1proxy.ValidateImage(bytes.NewReader(head))
	if !ok {
		return nil, psda1proxy.ErrInvalidFormat
	}

	ct := sda1FormatToMIME[format]
	if ct == "" {
		ct = http.DetectContentType(head)
	}

	// Cap body at p.sda1.dev's 5 MB limit so oversize files fail fast without
	// hitting the upstream API.
	reader := io.MultiReader(bytes.NewReader(head), body)
	data, err := io.ReadAll(io.LimitReader(reader, sda1MaxImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("sda1 s3 read body: %w", err)
	}
	if int64(len(data)) > sda1MaxImageBytes {
		return nil, errFileTooBig
	}

	sum := md5.Sum(data)
	md5hex := hex.EncodeToString(sum[:])
	etag := `"` + md5hex + `"`

	// Check MD5 before uploading: p.sda1.dev cannot delete duplicate uploads.
	if d.hashStore != nil {
		if existingRemote, err := d.hashStore.Lookup(md5hex); err == nil && existingRemote != "" {
			if err := d.pathStore.Store(path, existingRemote); err != nil {
				return nil, fmt.Errorf("sda1 s3 store dedup mapping: %w", err)
			}
			return &storage.PutResult{
				ID:      existingRemote,
				Path:    existingRemote,
				ETag:    etag,
				DupPath: existingRemote,
			}, nil
		}
	}

	res, err := d.upstream.Put(path, ct, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	remotePath := res.Path
	if remotePath == "" {
		remotePath = res.ID
	}
	if remotePath == "" {
		return nil, errors.New("sda1 s3: upstream returned empty path")
	}

	if err := d.pathStore.Store(path, remotePath); err != nil {
		return nil, fmt.Errorf("sda1 s3 store path mapping: %w", err)
	}
	if d.hashStore != nil {
		_ = d.hashStore.Store(md5hex, remotePath)
	}

	if res.ETag == "" {
		res.ETag = etag
	}
	res.ID = remotePath
	res.Path = remotePath
	return res, nil
}

func (d *Sda1DBDriver) lookupRemote(path string) (string, error) {
	if d.pathStore == nil {
		return "", errKeyNotFound
	}
	remotePath, err := d.pathStore.Lookup(path)
	if err != nil {
		return "", err
	}
	if remotePath == "" {
		return "", errKeyNotFound
	}
	return remotePath, nil
}

func (d *Sda1DBDriver) Get(path string) (io.ReadCloser, int64, string, error) {
	remotePath, err := d.lookupRemote(path)
	if err != nil {
		return nil, 0, "", err
	}
	return d.upstream.Get(remotePath)
}

func (d *Sda1DBDriver) Head(path string) (int64, string, error) {
	remotePath, err := d.lookupRemote(path)
	if err != nil {
		return 0, "", err
	}
	return d.upstream.Head(remotePath)
}

// Delete removes only the logical path mapping from pathStore.
// p.sda1.dev does not provide an object deletion API, and hashStore keeps
// md5 -> remotePath so re-uploading identical bytes avoids wasting uploads.
func (d *Sda1DBDriver) Delete(path string) error {
	if d.pathStore == nil {
		return nil
	}
	return d.pathStore.Delete(path)
}
