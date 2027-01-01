// Package s3 keeps raw messages in a bucket of an S3-compatible object store.
package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/m0wfo/plume/internal/store"
)

const (
	// timeout is how long an operation may take, except for reading a blob.
	timeout = 2 * time.Minute
	// headerTimeout is how long the server may take to start its answer.
	headerTimeout = 30 * time.Second
)

// Bucket is a store.BlobStore.
type Bucket struct {
	client *s3.Client
	name   string
}

// Open connects to a bucket that exists. An endpoint is the URL of a server other
// than AWS. The credentials and the region come from the places where AWS tools
// look for them, such as AWS_ACCESS_KEY_ID and the role of the machine.
func Open(ctx context.Context, name, endpoint string) (*Bucket, error) {
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithHTTPClient(awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
			t.ResponseHeaderTimeout = headerTimeout
		})),
		// Not all other servers know the newer checksums. Put sends an MD5 instead.
		config.WithRequestChecksumCalculation(aws.RequestChecksumCalculationWhenRequired),
		config.WithResponseChecksumValidation(aws.ResponseChecksumValidationWhenRequired),
	)
	if err != nil {
		return nil, err
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = &endpoint
			o.UsePathStyle = true // or the bucket would have to be a host name
			if o.Region == "" {
				o.Region = "us-east-1" // most other servers ignore it, but it has to be set
			}
		}
	})
	b := &Bucket{client: client, name: name}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &name}); err != nil {
		return nil, fmt.Errorf("bucket %s: %w", name, err)
	}
	return b, nil
}

// Put reads everything into memory, because a request that failed has to be sent
// again from the start.
func (b *Bucket) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	// The server refuses the blob if it arrives damaged.
	sum := md5.Sum(data)
	_, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        &b.name,
		Key:           &key,
		Body:          bytes.NewReader(data),
		ContentLength: &size,
		ContentMD5:    aws.String(base64.StdEncoding.EncodeToString(sum[:])),
		ContentType:   aws.String("message/rfc822"),
	})
	return err
}

func (b *Bucket) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	input := &s3.GetObjectInput{Bucket: &b.name, Key: &key}
	switch {
	case length == 0:
		return http.NoBody, nil // there is no way to ask for nothing
	case length > 0:
		input.Range = aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	case offset > 0:
		input.Range = aws.String(fmt.Sprintf("bytes=%d-", offset))
	}
	output, err := b.client.GetObject(ctx, input)
	if missing := (*types.NoSuchKey)(nil); errors.As(err, &missing) {
		return nil, store.ErrNoBlob
	} else if err != nil {
		return nil, err
	}
	return output.Body, nil
}

func (b *Bucket) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b.name, Key: &key})
	return err
}

func (b *Bucket) List(ctx context.Context, prefix string) iter.Seq2[store.BlobInfo, error] {
	return func(yield func(store.BlobInfo, error) bool) {
		pages := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: &b.name, Prefix: &prefix})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				yield(store.BlobInfo{}, err)
				return
			}
			for _, object := range page.Contents {
				if !yield(store.BlobInfo{Key: aws.ToString(object.Key), ModifiedAt: aws.ToTime(object.LastModified)}, nil) {
					return
				}
			}
		}
	}
}
