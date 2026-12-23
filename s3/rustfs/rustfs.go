package rustfs

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Matkurban/server-tools/errs"
	"github.com/Matkurban/server-tools/s3"
	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	aws3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

const (
	defaultRegion = "us-east-1"

	minPartSize int64 = 1024 * 1024 * 5        // 5MB
	maxPartSize int64 = 1024 * 1024 * 1024 * 5 // 5GB
	maxNumSize  int64 = 10000

	maxImageWidth      = 1024
	maxImageHeight     = 1024
	maxImageSize       = 1024 * 1024 * 50
	imageThumbnailPath = "server/thumbnail"

	successCode = http.StatusOK
)

var _ s3.Interface = (*RustFS)(nil)

type Config struct {
	Bucket          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	SignEndpoint    string
	Region          string
	PublicRead      bool
}

type RustFS struct {
	conf       Config
	bucket     string
	region     string
	signOrigin string
	signPrefix string
	client     *aws3.Client
	presign    *aws3.PresignClient
	mu         sync.Mutex
	inited     bool
	cache      Cache
}

func parseEndpoint(raw string) (origin string, prefix string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("rustfs endpoint is empty")
	}
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		trimmed = "http://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", err
	}
	if u.Host == "" {
		return "", "", fmt.Errorf("invalid rustfs endpoint: %s", raw)
	}
	prefix = strings.TrimRight(u.Path, "/")
	origin = u.Scheme + "://" + u.Host
	return origin, prefix, nil
}

func newS3Client(baseEndpoint, region string, creds aws.CredentialsProvider) *aws3.Client {
	return aws3.New(aws3.Options{
		BaseEndpoint:               aws.String(baseEndpoint),
		Region:                     region,
		Credentials:                creds,
		UsePathStyle:               true,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
}

func NewRustFS(ctx context.Context, cache Cache, conf Config) (*RustFS, error) {
	if strings.TrimSpace(conf.Bucket) == "" {
		return nil, errors.New("rustfs bucket is empty")
	}
	region := strings.TrimSpace(conf.Region)
	if region == "" {
		region = defaultRegion
	}

	internalOrigin, internalPrefix, err := parseEndpoint(conf.Endpoint)
	if err != nil {
		return nil, err
	}
	internalBase := internalOrigin + internalPrefix

	signOrigin := internalOrigin
	signPrefix := internalPrefix
	if strings.TrimSpace(conf.SignEndpoint) != "" && conf.SignEndpoint != conf.Endpoint {
		signOrigin, signPrefix, err = parseEndpoint(conf.SignEndpoint)
		if err != nil {
			return nil, err
		}
	}

	creds := credentials.NewStaticCredentialsProvider(conf.AccessKeyID, conf.SecretAccessKey, conf.SessionToken)
	internalClient := newS3Client(internalBase, region, creds)

	var signClient *aws3.Client
	if signOrigin == internalBase {
		signClient = internalClient
	} else {
		signClient = newS3Client(signOrigin, region, creds)
	}

	r := &RustFS{
		conf:       conf,
		bucket:     conf.Bucket,
		region:     region,
		signOrigin: signOrigin,
		signPrefix: signPrefix,
		client:     internalClient,
		presign:    aws3.NewPresignClient(signClient),
		cache:      cache,
	}
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *RustFS) initRustFS(ctx context.Context) error {
	if r.inited {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inited {
		return nil
	}

	_, err := r.client.HeadBucket(ctx, &aws3.HeadBucketInput{
		Bucket: aws.String(r.bucket),
	})
	if err != nil {
		if !r.IsNotFound(err) {
			return fmt.Errorf("check rustfs bucket %q error: %w", r.bucket, err)
		}
		if _, err = r.client.CreateBucket(ctx, &aws3.CreateBucketInput{
			Bucket: aws.String(r.bucket),
		}); err != nil {
			var owned *types.BucketAlreadyOwnedByYou
			var exists *types.BucketAlreadyExists
			if !errors.As(err, &owned) && !errors.As(err, &exists) {
				return fmt.Errorf("create rustfs bucket %q error: %w", r.bucket, err)
			}
		}
	}

	if r.conf.PublicRead {
		policy := fmt.Sprintf(
			`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["*"]},"Action":["s3:GetObject"],"Resource":["arn:aws:s3:::%s/*"]}]}`,
			r.bucket,
		)
		if _, err = r.client.PutBucketPolicy(ctx, &aws3.PutBucketPolicyInput{
			Bucket: aws.String(r.bucket),
			Policy: aws.String(policy),
		}); err != nil {
			return fmt.Errorf("set rustfs bucket policy error: %w", err)
		}
	}

	r.inited = true
	return nil
}

func (r *RustFS) Engine() string {
	return "rustfs"
}

func (r *RustFS) PartLimit() (*s3.PartLimit, error) {
	return &s3.PartLimit{
		MinPartSize: minPartSize,
		MaxPartSize: maxPartSize,
		MaxNumSize:  maxNumSize,
	}, nil
}

func (r *RustFS) PartSize(_ context.Context, size int64) (int64, error) {
	if size <= 0 {
		return 0, errors.New("size must be greater than 0")
	}
	if size > maxPartSize*maxNumSize {
		return 0, errors.New("rustfs object size exceeds maximum allowed limit")
	}
	if size <= minPartSize*maxNumSize {
		return minPartSize, nil
	}
	partSize := size / maxNumSize
	if size%maxNumSize != 0 {
		partSize++
	}
	return partSize, nil
}

func normalizeETag(etag string) string {
	return strings.ToLower(strings.Trim(etag, `"'`))
}

func (r *RustFS) applySignPrefix(rawURL string) (string, error) {
	if r.signPrefix == "" {
		return rawURL, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.Path = path.Join(r.signPrefix, u.Path)
	if u.RawPath != "" {
		u.RawPath = r.signPrefix + u.RawPath
	}
	return u.String(), nil
}

func (r *RustFS) InitiateMultipartUpload(ctx context.Context, name string, opt *s3.PutOption) (*s3.InitiateMultipartUploadResult, error) {
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	input := &aws3.CreateMultipartUploadInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(name),
	}
	if opt != nil && opt.ContentType != "" {
		input.ContentType = aws.String(opt.ContentType)
	}
	res, err := r.client.CreateMultipartUpload(ctx, input)
	if err != nil {
		return nil, err
	}
	if res.UploadId == nil || *res.UploadId == "" {
		return nil, errors.New("CreateMultipartUpload returned empty uploadId")
	}
	return &s3.InitiateMultipartUploadResult{
		Bucket:   r.bucket,
		Key:      name,
		UploadID: *res.UploadId,
	}, nil
}

func (r *RustFS) CompleteMultipartUpload(ctx context.Context, uploadID string, name string, parts []s3.Part) (*s3.CompleteMultipartUploadResult, error) {
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	completedParts := make([]types.CompletedPart, len(parts))
	for i, part := range parts {
		completedParts[i] = types.CompletedPart{
			PartNumber: aws.Int32(int32(part.PartNumber)),
			ETag:       aws.String(normalizeETag(part.ETag)),
		}
	}
	res, err := r.client.CompleteMultipartUpload(ctx, &aws3.CompleteMultipartUploadInput{
		Bucket:   aws.String(r.bucket),
		Key:      aws.String(name),
		UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: completedParts,
		},
	})
	if err != nil {
		return nil, err
	}
	var etag string
	if res.ETag != nil {
		etag = normalizeETag(*res.ETag)
	}
	var location string
	if res.Location != nil {
		location = *res.Location
	}
	r.delObjectImageInfoKey(ctx, name, 0)
	return &s3.CompleteMultipartUploadResult{
		Location: location,
		Bucket:   r.bucket,
		Key:      name,
		ETag:     etag,
	}, nil
}

func (r *RustFS) AbortMultipartUpload(ctx context.Context, uploadID string, name string) error {
	if err := r.initRustFS(ctx); err != nil {
		return err
	}
	_, err := r.client.AbortMultipartUpload(ctx, &aws3.AbortMultipartUploadInput{
		Bucket:   aws.String(r.bucket),
		Key:      aws.String(name),
		UploadId: aws.String(uploadID),
	})
	return err
}

func (r *RustFS) ListUploadedParts(ctx context.Context, uploadID string, name string, partNumberMarker int, maxParts int) (*s3.ListUploadedPartsResult, error) {
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	res, err := r.client.ListParts(ctx, &aws3.ListPartsInput{
		Bucket:           aws.String(r.bucket),
		Key:              aws.String(name),
		UploadId:         aws.String(uploadID),
		PartNumberMarker: aws.String(strconv.Itoa(partNumberMarker)),
		MaxParts:         aws.Int32(int32(maxParts)),
	})
	if err != nil {
		return nil, err
	}
	out := &s3.ListUploadedPartsResult{
		Key:           name,
		UploadID:      uploadID,
		UploadedParts: make([]s3.UploadedPart, 0, len(res.Parts)),
	}
	if res.MaxParts != nil {
		out.MaxParts = int(*res.MaxParts)
	}
	if res.NextPartNumberMarker != nil {
		out.NextPartNumberMarker, _ = strconv.Atoi(*res.NextPartNumberMarker)
	}
	for _, p := range res.Parts {
		var item s3.UploadedPart
		if p.PartNumber != nil {
			item.PartNumber = int(*p.PartNumber)
		}
		if p.LastModified != nil {
			item.LastModified = *p.LastModified
		}
		if p.ETag != nil {
			item.ETag = normalizeETag(*p.ETag)
		}
		if p.Size != nil {
			item.Size = *p.Size
		}
		out.UploadedParts = append(out.UploadedParts, item)
	}
	return out, nil
}

func (r *RustFS) AuthSign(ctx context.Context, uploadID string, name string, expire time.Duration, partNumbers []int) (*s3.AuthSignResult, error) {
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	res := &s3.AuthSignResult{
		Parts: make([]s3.SignPart, 0, len(partNumbers)),
	}
	for _, number := range partNumbers {
		presigned, err := r.presign.PresignUploadPart(ctx, &aws3.UploadPartInput{
			Bucket:     aws.String(r.bucket),
			Key:        aws.String(name),
			UploadId:   aws.String(uploadID),
			PartNumber: aws.Int32(int32(number)),
		}, aws3.WithPresignExpires(expire), withCleanQueryPresigner(nil))
		if err != nil {
			return nil, err
		}
		fullURL, err := r.applySignPrefix(presigned.URL)
		if err != nil {
			return nil, err
		}
		u, err := url.Parse(fullURL)
		if err != nil {
			return nil, err
		}
		query := u.Query()
		u.RawQuery = ""
		baseStr := u.String()
		if res.URL == "" {
			res.URL = baseStr
		}
		partURL := baseStr
		if res.URL == baseStr {
			partURL = ""
		}
		res.Parts = append(res.Parts, s3.SignPart{
			PartNumber: number,
			URL:        partURL,
			Query:      query,
			Header:     presigned.SignedHeader,
		})
	}
	return res, nil
}

func (r *RustFS) PresignedPutObject(ctx context.Context, name string, expire time.Duration, _ *s3.PutOption) (*s3.PresignedPutResult, error) {
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	presigned, err := r.presign.PresignPutObject(ctx, &aws3.PutObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(name),
	}, aws3.WithPresignExpires(expire), withCleanQueryPresigner(nil))
	if err != nil {
		return nil, err
	}
	fullURL, err := r.applySignPrefix(presigned.URL)
	if err != nil {
		return nil, err
	}
	return &s3.PresignedPutResult{URL: fullURL}, nil
}

func (r *RustFS) DeleteObject(ctx context.Context, name string) error {
	if err := r.initRustFS(ctx); err != nil {
		return err
	}
	info, err := r.StatObject(ctx, name)
	if err != nil {
		if r.IsNotFound(err) {
			return nil
		}
		return err
	}
	if err := r.clearObjectImageInfoKey(ctx, name, info.ETag); err != nil {
		return err
	}
	_, err = r.client.DeleteObject(ctx, &aws3.DeleteObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(name),
	})
	if err != nil && r.IsNotFound(err) {
		return nil
	}
	return err
}

func escapeCopySource(bucket, key string) string {
	segments := strings.Split(strings.TrimPrefix(key, "/"), "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return url.PathEscape(bucket) + "/" + strings.Join(segments, "/")
}

func (r *RustFS) CopyObject(ctx context.Context, src string, dst string) (*s3.CopyObjectInfo, error) {
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	res, err := r.client.CopyObject(ctx, &aws3.CopyObjectInput{
		Bucket:     aws.String(r.bucket),
		CopySource: aws.String(escapeCopySource(r.bucket, src)),
		Key:        aws.String(dst),
	})
	if err != nil {
		return nil, err
	}
	if res.CopyObjectResult == nil || res.CopyObjectResult.ETag == nil || *res.CopyObjectResult.ETag == "" {
		return nil, errors.New("CopyObject returned empty ETag")
	}
	return &s3.CopyObjectInfo{
		Key:  dst,
		ETag: normalizeETag(*res.CopyObjectResult.ETag),
	}, nil
}

func (r *RustFS) StatObject(ctx context.Context, name string) (*s3.ObjectInfo, error) {
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	res, err := r.client.HeadObject(ctx, &aws3.HeadObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(name),
	})
	if err != nil {
		return nil, err
	}
	if res.ETag == nil || *res.ETag == "" {
		return nil, errors.New("HeadObject returned empty ETag")
	}
	var size int64
	if res.ContentLength != nil {
		size = *res.ContentLength
	}
	lastModified := time.Unix(0, 0)
	if res.LastModified != nil {
		lastModified = *res.LastModified
	}
	return &s3.ObjectInfo{
		ETag:         normalizeETag(*res.ETag),
		Key:          name,
		Size:         size,
		LastModified: lastModified,
	}, nil
}

func (r *RustFS) IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	unwrapped := errs.Unwrap(err)
	var noSuchKey *types.NoSuchKey
	var notFound *types.NotFound
	var noSuchBucket *types.NoSuchBucket
	if errors.As(unwrapped, &noSuchKey) || errors.As(unwrapped, &notFound) || errors.As(unwrapped, &noSuchBucket) {
		return true
	}
	var respErr *awshttp.ResponseError
	if errors.As(unwrapped, &respErr) && respErr != nil && respErr.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(unwrapped, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "NoSuchBucket", "404":
			return true
		}
	}
	return false
}

func (r *RustFS) PresignedGetObject(ctx context.Context, name string, expire time.Duration, query url.Values) (string, error) {
	if expire <= 0 {
		expire = time.Hour * 24 * 7 // S3 SigV4 max presign TTL is 7 days
	} else if expire < time.Second {
		expire = time.Second
	} else if expire > time.Hour*24*7 {
		expire = time.Hour * 24 * 7
	}

	if r.conf.PublicRead {
		segments := strings.Split(strings.TrimPrefix(name, "/"), "/")
		for i, seg := range segments {
			segments[i] = url.PathEscape(seg)
		}
		u, err := url.Parse(r.signOrigin + r.signPrefix + "/" + url.PathEscape(r.bucket) + "/" + strings.Join(segments, "/"))
		if err != nil {
			return "", err
		}
		if len(query) > 0 {
			u.RawQuery = query.Encode()
		}
		return u.String(), nil
	}

	presigned, err := r.presign.PresignGetObject(ctx, &aws3.GetObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(name),
	}, aws3.WithPresignExpires(expire), withCleanQueryPresigner(query))
	if err != nil {
		return "", err
	}
	return r.applySignPrefix(presigned.URL)
}

func (r *RustFS) AccessURL(ctx context.Context, name string, expire time.Duration, opt *s3.AccessURLOption) (string, error) {
	if opt != nil && opt.Image != nil {
		opt.Filename = ""
		opt.ContentType = ""
	}
	if err := r.initRustFS(ctx); err != nil {
		return "", err
	}
	reqParams := make(url.Values)
	if opt != nil {
		if opt.ContentType != "" {
			reqParams.Set("response-content-type", opt.ContentType)
		}
		if opt.Filename != "" {
			reqParams.Set("response-content-disposition", `attachment; filename*=UTF-8''`+url.PathEscape(opt.Filename))
		}
	}
	if opt == nil || opt.Image == nil ||
		(opt.Image.Width < 0 && opt.Image.Height < 0 && opt.Image.Format == "") ||
		(opt.Image.Width > maxImageWidth || opt.Image.Height > maxImageHeight) {
		return r.PresignedGetObject(ctx, name, expire, reqParams)
	}
	return r.getImageThumbnailURL(ctx, name, expire, opt.Image)
}

func (r *RustFS) getObjectData(ctx context.Context, name string, limit int64) ([]byte, error) {
	res, err := r.client.GetObject(ctx, &aws3.GetObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(name),
	})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if limit < 0 {
		return io.ReadAll(res.Body)
	}
	return io.ReadAll(io.LimitReader(res.Body, limit))
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func deriveSigV4Key(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}

func (r *RustFS) FormData(ctx context.Context, name string, size int64, contentType string, duration time.Duration) (*s3.FormData, error) {
	if err := r.initRustFS(ctx); err != nil {
		return nil, err
	}
	if duration <= 0 {
		duration = 10 * time.Minute
	}
	now := time.Now().UTC()
	expires := now.Add(duration)
	dateStamp := now.Format("20060102")
	amzDate := now.Format("20060102T150405Z")
	credential := fmt.Sprintf("%s/%s/%s/s3/aws4_request", r.conf.AccessKeyID, dateStamp, r.region)
	statusStr := strconv.Itoa(successCode)

	conditions := []any{
		map[string]string{"bucket": r.bucket},
		map[string]string{"key": name},
		map[string]string{"success_action_status": statusStr},
		map[string]string{"x-amz-algorithm": "AWS4-HMAC-SHA256"},
		map[string]string{"x-amz-credential": credential},
		map[string]string{"x-amz-date": amzDate},
	}
	fields := map[string]string{
		"bucket":                r.bucket,
		"key":                   name,
		"success_action_status": statusStr,
		"x-amz-algorithm":       "AWS4-HMAC-SHA256",
		"x-amz-credential":      credential,
		"x-amz-date":            amzDate,
	}
	if contentType != "" {
		conditions = append(conditions, map[string]string{"Content-Type": contentType})
		fields["Content-Type"] = contentType
	}
	if r.conf.SessionToken != "" {
		conditions = append(conditions, map[string]string{"x-amz-security-token": r.conf.SessionToken})
		fields["x-amz-security-token"] = r.conf.SessionToken
	}
	if size > 0 {
		conditions = append(conditions, []any{"content-length-range", 0, size})
	}

	policyDoc := map[string]any{
		"expiration": expires.Format("2006-01-02T15:04:05.000Z"),
		"conditions": conditions,
	}
	policyBytes, err := json.Marshal(policyDoc)
	if err != nil {
		return nil, err
	}
	encodedPolicy := base64.StdEncoding.EncodeToString(policyBytes)
	signingKey := deriveSigV4Key(r.conf.SecretAccessKey, dateStamp, r.region, "s3")
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(encodedPolicy)))

	fields["policy"] = encodedPolicy
	fields["x-amz-signature"] = signature

	postURL := r.signOrigin + r.signPrefix + "/" + url.PathEscape(r.bucket)
	return &s3.FormData{
		URL:          postURL,
		File:         "file",
		Header:       nil,
		FormData:     fields,
		Expires:      expires,
		SuccessCodes: []int{successCode},
	}, nil
}

func (r *RustFS) clearObjectImageInfoKey(ctx context.Context, name string, etag string) error {
	if err := r.initRustFS(ctx); err != nil {
		return err
	}
	if etag != "" {
		prefix := path.Join(imageThumbnailPath, etag) + "/"
		paginator := aws3.NewListObjectsV2Paginator(r.client, &aws3.ListObjectsV2Input{
			Bucket: aws.String(r.bucket),
			Prefix: aws.String(prefix),
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return err
			}
			if len(page.Contents) == 0 {
				continue
			}
			objs := make([]types.ObjectIdentifier, 0, len(page.Contents))
			for _, item := range page.Contents {
				if item.Key == nil {
					continue
				}
				if r.cache != nil {
					_ = r.cache.DelObjectImageInfoKey(ctx, *item.Key)
				}
				objs = append(objs, types.ObjectIdentifier{Key: item.Key})
			}
			if len(objs) > 0 {
				if _, err := r.client.DeleteObjects(ctx, &aws3.DeleteObjectsInput{
					Bucket: aws.String(r.bucket),
					Delete: &types.Delete{Objects: objs, Quiet: aws.Bool(true)},
				}); err != nil {
					return err
				}
			}
		}
	}
	if r.cache != nil {
		return r.cache.DelObjectImageInfoKey(ctx, name)
	}
	return nil
}

func withCleanQueryPresigner(extraQuery url.Values) func(options *aws3.PresignOptions) {
	return func(options *aws3.PresignOptions) {
		options.Presigner = &cleanQueryPresignerV4{
			extraQuery: extraQuery,
			presigner:  options.Presigner,
		}
	}
}

type cleanQueryPresignerV4 struct {
	extraQuery url.Values
	presigner  aws3.HTTPPresignerV4
}

func (p *cleanQueryPresignerV4) PresignHTTP(
	ctx context.Context,
	creds aws.Credentials,
	req *http.Request,
	payloadHash string,
	service string,
	region string,
	signingTime time.Time,
	optFns ...func(*v4.SignerOptions),
) (string, http.Header, error) {
	optFns = append(optFns, func(options *v4.SignerOptions) {
		options.DisableHeaderHoisting = true
	})
	req.Header.Del("Amz-Sdk-Request")
	if len(p.extraQuery) > 0 {
		q := req.URL.Query()
		for k, vals := range p.extraQuery {
			for _, v := range vals {
				q.Set(k, v)
			}
		}
		req.URL.RawQuery = q.Encode()
	}
	return p.presigner.PresignHTTP(ctx, creds, req, payloadHash, service, region, signingTime, optFns...)
}
