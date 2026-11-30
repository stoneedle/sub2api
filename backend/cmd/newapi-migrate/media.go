package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/migration/newapi"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func mediaArchiveFile(bundleFile, sourceEnv, dir string, export bool) (*newapi.MediaExportReceipt, error) {
	if bundleFile == "" || dir == "" {
		return nil, errors.New("media archive operations require a private bundle and -media-dir")
	}
	bundle, err := newapi.OpenBundle(bundleFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = bundle.Close() }()
	if !export {
		return newapi.VerifyMediaExport(bundle, dir)
	}
	values, err := readSourceEnvironment(sourceEnv)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"MEDIA_S3_ENDPOINT", "MEDIA_S3_BUCKET", "MEDIA_S3_REGION", "MEDIA_S3_ACCESS_KEY", "MEDIA_S3_SECRET_KEY"} {
		if strings.TrimSpace(values[key]) == "" {
			return nil, errors.New("source dotenv must explicitly contain all five MEDIA_S3 fields; process fallback is forbidden")
		}
	}
	endpoint, err := url.Parse(values["MEDIA_S3_ENDPOINT"])
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, errors.New("source MEDIA_S3_ENDPOINT must be an explicit HTTP(S) URL without credentials/query/fragment")
	}
	client := s3.New(s3.Options{BaseEndpoint: aws.String(endpoint.String()), Region: values["MEDIA_S3_REGION"], UsePathStyle: true, Credentials: credentials.NewStaticCredentialsProvider(values["MEDIA_S3_ACCESS_KEY"], values["MEDIA_S3_SECRET_KEY"], ""), HTTPClient: &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	return newapi.ExportMediaObjects(ctx, bundle, dir, func(ctx context.Context, key string) (io.ReadCloser, error) {
		result, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(values["MEDIA_S3_BUCKET"]), Key: aws.String(key)})
		if err != nil {
			return nil, err
		}
		return result.Body, nil
	})
}
