package rustfs

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/Matkurban/server-tools/errs"
	"github.com/Matkurban/server-tools/log"
	"github.com/Matkurban/server-tools/s3"
	"github.com/aws/aws-sdk-go-v2/aws"
	aws3 "github.com/aws/aws-sdk-go-v2/service/s3"
)

func (r *RustFS) getImageThumbnailURL(ctx context.Context, name string, expire time.Duration, opt *s3.Image) (string, error) {
	loadInfo := func(ctx context.Context) (*ImageInfo, image.Image, error) {
		return r.getObjectImageInfo(ctx, name)
	}

	var (
		img  image.Image
		info *ImageInfo
		err  error
	)
	if r.cache != nil {
		info, err = r.cache.GetImageObjectKeyInfo(ctx, name, func(ctx context.Context) (*ImageInfo, error) {
			var loadErr error
			info, img, loadErr = loadInfo(ctx)
			return info, loadErr
		})
	} else {
		info, img, err = loadInfo(ctx)
	}
	if err != nil {
		return "", err
	}
	if !info.IsImg {
		return "", errs.New("object not image").Wrap()
	}

	targetWidth := opt.Width
	targetHeight := opt.Height
	if targetWidth > info.Width || targetWidth <= 0 {
		targetWidth = info.Width
	}
	if targetHeight > info.Height || targetHeight <= 0 {
		targetHeight = info.Height
	}
	targetFormat := strings.ToLower(opt.Format)
	if targetFormat == formatJpg {
		targetFormat = formatJpeg
	}
	switch targetFormat {
	case formatPng, formatJpeg, formatGif:
	default:
		targetFormat = formatPng
	}

	reqParams := make(url.Values)
	if targetWidth == info.Width && targetHeight == info.Height && (targetFormat == info.Format || opt.Format == "") {
		reqParams.Set("response-content-type", "image/"+info.Format)
		return r.PresignedGetObject(ctx, name, expire, reqParams)
	}

	buildThumbnail := func(ctx context.Context) (string, error) {
		if img == nil {
			data, getErr := r.getObjectData(ctx, name, maxImageSize)
			if getErr != nil {
				return "", getErr
			}
			img, _, getErr = ImageStat(bytes.NewReader(data))
			if getErr != nil {
				return "", getErr
			}
		}
		thumbnail := resizeImage(img, targetWidth, targetHeight)
		buf := bytes.NewBuffer(nil)
		var encErr error
		switch targetFormat {
		case formatPng:
			encErr = png.Encode(buf, thumbnail)
		case formatJpeg:
			encErr = jpeg.Encode(buf, thumbnail, &jpeg.Options{Quality: 40})
		case formatGif:
			encErr = gif.Encode(buf, thumbnail, nil)
		}
		if encErr != nil {
			return "", errs.WrapMsg(encErr, "encode failed", "type", targetFormat)
		}
		cacheKey := path.Join(imageThumbnailPath, info.Etag, fmt.Sprintf("image_w%d_h%d.%s", targetWidth, targetHeight, targetFormat))
		contentType := "image/" + targetFormat
		_, putErr := r.client.PutObject(ctx, &aws3.PutObjectInput{
			Bucket:        aws.String(r.bucket),
			Key:           aws.String(cacheKey),
			Body:          bytes.NewReader(buf.Bytes()),
			ContentLength: aws.Int64(int64(buf.Len())),
			ContentType:   aws.String(contentType),
		})
		if putErr != nil {
			return "", putErr
		}
		return cacheKey, nil
	}

	var key string
	if r.cache != nil {
		key, err = r.cache.GetThumbnailKey(ctx, name, targetFormat, targetWidth, targetHeight, buildThumbnail)
	} else {
		key, err = buildThumbnail(ctx)
	}
	if err != nil {
		return "", err
	}
	reqParams.Set("response-content-type", "image/"+targetFormat)
	return r.PresignedGetObject(ctx, key, expire, reqParams)
}

func (r *RustFS) getObjectImageInfo(ctx context.Context, name string) (*ImageInfo, image.Image, error) {
	fileInfo, err := r.StatObject(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	if fileInfo.Size > maxImageSize {
		return nil, nil, errs.New("file size too large").Wrap()
	}
	imageData, err := r.getObjectData(ctx, name, fileInfo.Size)
	if err != nil {
		return nil, nil, err
	}
	var info ImageInfo
	decoded, format, decErr := ImageStat(bytes.NewReader(imageData))
	if decErr == nil {
		info.IsImg = true
		info.Format = format
		info.Width, info.Height = ImageWidthHeight(decoded)
	}
	info.Etag = fileInfo.ETag
	return &info, decoded, nil
}

func (r *RustFS) delObjectImageInfoKey(ctx context.Context, key string, size int64) {
	if r.cache == nil {
		return
	}
	if size > 0 && size > maxImageSize {
		return
	}
	if err := r.cache.DelObjectImageInfoKey(ctx, key); err != nil {
		log.ZError(ctx, "DelObjectImageInfoKey failed", err, "key", key)
	}
}
