package tray

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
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

// StatusIcon draws a small, antialiased top hat with a contrasting ribbon.
// The transparent gap around the status badge keeps it legible on any panel.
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
	ink := color.NRGBA{35, 31, 49, 255}
	if dark {
		ink = color.NRGBA{245, 243, 255, 255}
	}
	ribbon := color.NRGBA{241, 36, 139, 255}
	badge := color.NRGBA{133, 137, 155, 255}
	switch state {
	case StateBusy:
		badge = color.NRGBA{0, 181, 230, 255}
	case StatePending:
		badge = color.NRGBA{239, 166, 34, 255}
	case StateError:
		badge = color.NRGBA{239, 72, 88, 255}
	}
	// Supersample only on cache misses. Averaging premultiplied samples avoids
	// dark fringes at the transparent silhouette and badge edges.
	const samples = 4
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			var red, green, blue, alpha uint32
			for sy := 0; sy < samples; sy++ {
				for sx := 0; sx < samples; sx++ {
					px := float64(x) + (float64(sx)+0.5)/samples
					py := float64(y) + (float64(sy)+0.5)/samples
					var col color.NRGBA
					// Slightly tapered crown, rounded brim, and a vivid hatband.
					if py >= 5 && py < 22 && px >= 7+(py-5)*0.12 && px < 25-(py-5)*0.12 {
						col = ink
						if py >= 16 && py < 20 {
							col = ribbon
						}
					}
					if py >= 21 && py < 26 && math.Hypot(math.Max(5.5-px, math.Max(px-26.5, 0)), py-23.5) <= 2.5 {
						col = ink
					}
					if state != StateIdle {
						distance := math.Hypot(px-25, py-25)
						if distance < 7 {
							col = color.NRGBA{}
						}
						if distance < 5.25 {
							col = badge
						}
					}
					r, g, b, a := col.RGBA()
					red += r
					green += g
					blue += b
					alpha += a
				}
			}
			img.SetRGBA(x, y, color.RGBA{uint8(red / (samples * samples * 257)), uint8(green / (samples * samples * 257)), uint8(blue / (samples * samples * 257)), uint8(alpha / (samples * samples * 257))})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	data := buf.Bytes()
	iconCache.icons[iconKey{state, dark}] = data
	return data
}
