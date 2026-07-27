package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	// NOTE: feature/s3/manager is marked deprecated in favour of
	// feature/s3/transfermanager, but that replacement is still v0.x with an
	// unstable API. For a backup tool the stable v1 interface is the right
	// trade; revisit when transfermanager reaches v1.
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Uploader wraps the S3 client. It deliberately exposes only Put: this tool
// never deletes anything from the bucket, so there is no delete path to call by
// accident. The credentials it is given need PutObject only.
type Uploader struct {
	client   *s3.Client
	uploader *manager.Uploader
	bucket   string
	dryRun   bool
	quiet    bool
	max      int
}

func NewUploader(ctx context.Context, c *Config) (*Uploader, error) {
	opts := []func(*awscfg.LoadOptions) error{
		awscfg.WithRegion(c.S3Region),
	}
	// Static keys are optional: leaving them empty lets the SDK fall back to an
	// instance profile / IRSA / container role.
	if c.S3AccessKeyID != "" {
		registerSecret(c.S3SecretKey)
		opts = append(opts, awscfg.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(
				c.S3AccessKeyID, c.S3SecretKey, c.S3SessionToken)))
	}
	base, err := awscfg.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("loading S3 config: %w", err)
	}

	s3opts := []func(*s3.Options){}
	if c.S3EndpointURL != "" {
		s3opts = append(s3opts, func(o *s3.Options) {
			o.BaseEndpoint = awsv2.String(c.S3EndpointURL)
		})
	}
	// Most S3-compatible providers require path-style addressing; real AWS S3
	// does not.
	if c.UsePathStyle() {
		s3opts = append(s3opts, func(o *s3.Options) { o.UsePathStyle = true })
	}

	client := s3.NewFromConfig(base, s3opts...)

	// Bundles routinely exceed the single-shot PutObject limit -- 5 GiB on AWS,
	// and S3-compatible providers frequently cap it far lower, which surfaces as
	// "EntityTooLarge". The transfer manager splits large objects into a
	// multipart upload automatically and leaves small ones as a single PUT.
	//
	// Part size matters: S3 allows at most 10,000 parts, so the part size sets
	// the ceiling on object size (64 MiB parts -> 640 GiB).
	up := manager.NewUploader(client, func(m *manager.Uploader) {
		m.PartSize = int64(c.S3PartSizeMB) * 1024 * 1024
		m.Concurrency = c.S3UploadConcurrency
	})

	return &Uploader{
		client:   client,
		uploader: up,
		bucket:   c.S3Bucket,
		dryRun:   c.DryRun,
		quiet:    c.Quiet,
		max:      c.MaxRetries,
	}, nil
}

// PutFile uploads one file to one key, with retries.
func (u *Uploader) PutFile(ctx context.Context, path, key string) error {
	if u.dryRun {
		progressf(u.quiet, "DRY_RUN: would upload %s -> s3://%s/%s",
			filepath.Base(path), u.bucket, key)
		return nil
	}

	delay := 5 * time.Second
	var last error
	for attempt := 1; ; attempt++ {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		// Multipart when the file exceeds PartSize, a plain PUT otherwise.
		_, err = u.uploader.Upload(ctx, &s3.PutObjectInput{
			Bucket: awsv2.String(u.bucket),
			Key:    awsv2.String(key),
			Body:   f,
		})
		f.Close()
		if err == nil {
			return nil
		}
		last = err
		if attempt >= u.max || ctx.Err() != nil {
			return fmt.Errorf("uploading %s after %d attempts: %w", key, attempt, last)
		}
		if err := sleepCtx(ctx, delay); err != nil {
			return err
		}
		delay *= 2
	}
}

// PutBytes uploads in-memory content, used for metadata and the manifest.
// Kept in memory rather than staged through a temp file so the tool needs no
// writable /tmp.
func (u *Uploader) PutBytes(ctx context.Context, data []byte, key string) error {
	if u.dryRun {
		progressf(u.quiet, "DRY_RUN: would upload %s -> s3://%s/%s",
			filepath.Base(key), u.bucket, key)
		return nil
	}
	delay := 5 * time.Second
	var last error
	for attempt := 1; ; attempt++ {
		_, err := u.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: awsv2.String(u.bucket),
			Key:    awsv2.String(key),
			Body:   bytes.NewReader(data),
		})
		if err == nil {
			return nil
		}
		last = err
		if attempt >= u.max || ctx.Err() != nil {
			return fmt.Errorf("uploading %s after %d attempts: %w", key, attempt, last)
		}
		if err := sleepCtx(ctx, delay); err != nil {
			return err
		}
		delay *= 2
	}
}

// PutTree uploads every file under root to keyPrefix, preserving relative
// paths. Used only for LFS objects, which are inherently one file per blob.
func (u *Uploader) PutTree(ctx context.Context, root, keyPrefix string) error {
	var firstErr error
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		key := keyPrefix + "/" + strings.ReplaceAll(rel, string(os.PathSeparator), "/")
		if perr := u.PutFile(ctx, path, key); perr != nil && firstErr == nil {
			firstErr = perr
		}
		return nil
	})
	if err != nil {
		return err
	}
	return firstErr
}
