// Command s3ctl inspects and damages a test bucket for scripts/e2e-container.sh.
//
//	s3ctl ls PREFIX | get KEY | put KEY <stdin | rm KEY | size PREFIX
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var errUsage = errors.New("usage: s3ctl ls|get|put|rm|size KEY, with S3_URL, S3_KEY_ID and S3_SECRET set")

func main() {
	err := run(context.Background(), os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string) error {
	target, err := url.Parse(os.Getenv("S3_URL"))
	if err != nil || len(args) != 2 {
		return errUsage
	}
	bucket := strings.Trim(target.Path, "/")
	client, err := minio.New(target.Host, &minio.Options{
		Creds: credentials.NewStaticV4(os.Getenv("S3_KEY_ID"), os.Getenv("S3_SECRET"), ""), Region: os.Getenv("S3_REGION"),
	})
	if err != nil {
		return fmt.Errorf("client: %w", err)
	}
	key := args[1]
	switch args[0] {
	case "ls", "size":
		return list(ctx, client, bucket, key, args[0] == "size")
	case "get":
		return get(ctx, client, bucket, key)
	case "put":
		body, readErr := io.ReadAll(os.Stdin)
		if readErr != nil {
			return fmt.Errorf("read stdin: %w", readErr)
		}
		_, err = client.PutObject(ctx, bucket, key, bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{})
	case "rm":
		err = client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{})
	default:
		return errUsage
	}
	if err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	return nil
}

func list(ctx context.Context, client *minio.Client, bucket, prefix string, totals bool) error {
	var count, size int64
	for info := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if info.Err != nil {
			return fmt.Errorf("ls: %w", info.Err)
		}
		count++
		size += info.Size
		if !totals {
			_, err := fmt.Fprintln(os.Stdout, info.Key)
			if err != nil {
				return fmt.Errorf("ls: %w", err)
			}
		}
	}
	if totals {
		_, err := fmt.Fprintln(os.Stdout, count, size)
		if err != nil {
			return fmt.Errorf("size: %w", err)
		}
	}
	return nil
}

func get(ctx context.Context, client *minio.Client, bucket, key string) error {
	object, err := client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return fmt.Errorf("get: %w", err)
	}
	_, err = io.Copy(os.Stdout, object)
	err = errors.Join(err, object.Close())
	if err != nil {
		return fmt.Errorf("get: %w", err)
	}
	return nil
}
