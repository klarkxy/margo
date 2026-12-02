package tray

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"sync"
)

type iconKey struct {
	state State
	dark  bool
}

var iconCache struct {
	sync.Mutex
	icons map[iconKey][]byte
}

func StatusIcon(state State, dark bool) []byte {
	iconCache.Lock()
	defer iconCache.Unlock()
	if iconCache.icons == nil {
		iconCache.icons = map[iconKey][]byte{}
	}
	if pngData := iconCache.icons[iconKey{state, dark}]; len(pngData) != 0 {
		return pngData
	}
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	black := color.RGBA{20, 20, 20, 255}
	if dark {
		black = color.RGBA{235, 235, 235, 255}
	}
	draw.Draw(img, image.Rect(10, 7, 23, 23), &image.Uniform{black}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(5, 21, 28, 26), &image.Uniform{black}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(9, 19, 24, 22), &image.Uniform{black}, image.Point{}, draw.Src)
	if state != StateIdle {
		dot := color.RGBA{120, 120, 120, 255}
		switch state {
		case StateBusy:
			dot = color.RGBA{36, 113, 224, 255}
		case StatePending:
			dot = color.RGBA{230, 135, 22, 255}
		case StateError:
			dot = color.RGBA{211, 47, 47, 255}
		}
		centerX, centerY, radius := 25, 25, 6
		for y := centerY - radius; y <= centerY+radius; y++ {
			for x := centerX - radius; x <= centerX+radius; x++ {
				dx, dy := x-centerX, y-centerY
				if dx*dx+dy*dy <= radius*radius {
					img.SetRGBA(x, y, dot)
				}
			}
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	data := buf.Bytes()
	iconCache.icons[iconKey{state, dark}] = data
	return data
}
