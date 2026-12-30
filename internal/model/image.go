package model

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/webp"
)

// Image is a picture in a tool's result. Its content is kept as an artifact.
type Image struct {
	Type  string `json:"type"`
	Hash  string `json:"hash"`
	Bytes []byte `json:"-"` // loaded for a call; without it, Note is sent instead
	Note  string `json:"-"`
}

// Limits of the providers for one image.
const (
	MaxImage     = 5 << 20 // bytes
	maxSide      = 8000    // pixels
	ImageTokens  = 1600    // a guess at what one costs
	noImageBytes = "(image no longer kept)"
)

// Missing is what a model is told in place of an image.
func (i Image) Missing() string {
	if i.Note != "" {
		return i.Note
	}
	return noImageBytes
}

// ImageType says what kind of image data really is, or why models cannot see it.
func ImageType(data []byte) (string, error) {
	if len(data) > MaxImage {
		return "", fmt.Errorf("it is over %d MB", MaxImage>>20)
	}
	c, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("it is no PNG, JPEG, GIF or WebP")
	}
	if c.Width > maxSide || c.Height > maxSide || c.Width < 1 || c.Height < 1 {
		return "", fmt.Errorf("it has %d by %d pixels, and %d on a side is the most", c.Width, c.Height, maxSide)
	}
	return "image/" + format, nil
}
