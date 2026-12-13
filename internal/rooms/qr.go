package rooms

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/http"

	"github.com/boombuler/barcode/qr"

	"github.com/bjaksic84/glas/internal/store"
)

const (
	qrSize  = 256 // the image's side in pixels, about
	qrQuiet = 4   // the margin in modules that ISO/IEC 18004 asks for
)

// qr is GET /host/rooms/{id}/qr.png: the join link as a QR code (spec section
// 2). An archived room's code is free again, so it has none (D-074).
func (h *Host) qr(w http.ResponseWriter, r *http.Request, _ store.User, room store.Room) {
	if room.Status == store.RoomArchived {
		h.o.Auth.NotFound(w, r)
		return
	}
	b, err := qrPNG(h.o.PublicURL.JoinPath("r", room.Code).String())
	if err != nil {
		h.failed(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, no-cache")
	_, _ = w.Write(b)
}

// qrPNG draws content as a QR code with error correction M, whole pixels per
// module and the quiet zone around it.
func qrPNG(content string) ([]byte, error) {
	code, err := qr.Encode(content, qr.M, qr.Auto)
	if err != nil {
		return nil, fmt.Errorf("qr code: %w", err)
	}
	n := code.Bounds().Dx()
	scale := max(1, qrSize/(n+2*qrQuiet))
	side := (n + 2*qrQuiet) * scale
	img := image.NewGray(image.Rect(0, 0, side, side))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	for y := range n {
		for x := range n {
			if c, _ := color.GrayModel.Convert(code.At(x, y)).(color.Gray); c.Y < 0x80 {
				px := image.Rect((x+qrQuiet)*scale, (y+qrQuiet)*scale, (x+qrQuiet+1)*scale, (y+qrQuiet+1)*scale)
				draw.Draw(img, px, image.Black, image.Point{}, draw.Src)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("qr code: %w", err)
	}
	return buf.Bytes(), nil
}
