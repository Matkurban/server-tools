package rustfs

import (
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

const (
	formatPng  = "png"
	formatJpeg = "jpeg"
	formatJpg  = "jpg"
	formatGif  = "gif"
)

func ImageStat(reader io.Reader) (image.Image, string, error) {
	return image.Decode(reader)
}

func ImageWidthHeight(img image.Image) (int, int) {
	bounds := img.Bounds().Max
	return bounds.X, bounds.Y
}

func resizeImage(img image.Image, maxWidth, maxHeight int) image.Image {
	bounds := img.Bounds()
	imgWidth := bounds.Max.X
	imgHeight := bounds.Max.Y
	if imgWidth <= 0 || imgHeight <= 0 || (maxWidth == 0 && maxHeight == 0) {
		return img
	}

	scaleWidth := float64(maxWidth) / float64(imgWidth)
	scaleHeight := float64(maxHeight) / float64(imgHeight)

	var scale float64
	switch {
	case maxWidth > 0 && maxHeight > 0:
		scale = min(scaleWidth, scaleHeight)
	case maxWidth > 0:
		scale = scaleWidth
	case maxHeight > 0:
		scale = scaleHeight
	default:
		return img
	}

	thumbnailWidth := max(int(float64(imgWidth)*scale), 1)
	thumbnailHeight := max(int(float64(imgHeight)*scale), 1)

	thumbnail := image.NewRGBA(image.Rect(0, 0, thumbnailWidth, thumbnailHeight))
	for y := range thumbnailHeight {
		srcY := int(float64(y) / scale)
		for x := range thumbnailWidth {
			srcX := int(float64(x) / scale)
			thumbnail.Set(x, y, img.At(srcX, srcY))
		}
	}
	return thumbnail
}
