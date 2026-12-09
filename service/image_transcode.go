package service

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"io"
)

// smallerJPEG uses the pixels already decoded during output validation.
func smallerJPEG(decoded image.Image, pngData []byte) []byte {
	// An acTL chunk before the first IDAT marks an APNG, even when Go's
	// PNG decoder only sees its default image. The chunk bounds are validated.
	for offset := len(pngSignature); offset+12 <= len(pngData); {
		kind := string(pngData[offset+4 : offset+8])
		if kind == "acTL" {
			return nil
		}
		if kind == "IDAT" {
			break
		}
		offset += 12 + int(binary.BigEndian.Uint32(pngData[offset:offset+4]))
	}
	opaque, ok := decoded.(interface{ Opaque() bool })
	if !ok || !opaque.Opaque() {
		return nil
	}
	jpegData := smallerJPEGBuffer{limit: len(pngData) - 1}
	if err := jpeg.Encode(&jpegData, decoded, &jpeg.Options{Quality: 90}); err != nil {
		return nil
	}
	return jpegData.data.Bytes()
}

// smallerJPEGBuffer caps output allocation when a PNG already compresses well.
type smallerJPEGBuffer struct {
	data  bytes.Buffer
	limit int
}

func (buf *smallerJPEGBuffer) Write(data []byte) (int, error) {
	if len(data) > buf.limit-buf.data.Len() {
		return 0, io.ErrShortWrite
	}
	return buf.data.Write(data)
}
