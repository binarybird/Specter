package model

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

func TestImageType(t *testing.T) {
	small, wide := image.NewGray(image.Rect(0, 0, 3, 2)), image.NewGray(image.Rect(0, 0, 8001, 1))
	var p, j, g, w bytes.Buffer
	png.Encode(&p, small)
	jpeg.Encode(&j, small, nil)
	gif.Encode(&g, small, nil)
	png.Encode(&w, wide)
	webp, _ := base64.StdEncoding.DecodeString("UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA==")
	for want, data := range map[string][]byte{"image/png": p.Bytes(), "image/jpeg": j.Bytes(), "image/gif": g.Bytes(), "image/webp": webp} {
		if got, err := ImageType(data); got != want || err != nil {
			t.Errorf("%s: %q %v", want, got, err)
		}
	}
	for name, data := range map[string][]byte{"wide": w.Bytes(), "text": []byte("<svg/>"), "empty": nil, "big": append(p.Bytes(), make([]byte, MaxImage)...)} {
		if got, err := ImageType(data); err == nil {
			t.Errorf("%s: %q", name, got)
		}
	}
}
