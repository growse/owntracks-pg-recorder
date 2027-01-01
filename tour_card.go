package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"net/http"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// A tour's card is the picture that chat apps and social sites show with its link: the track so
// far, drawn on its own without a map under it, with the tour's label and when it is.

const (
	cardWidth        = 1200
	cardHeight       = 630
	cardBandHeight   = 150
	cardPadding      = 60
	cardTitleSize    = 56
	cardSubtitleSize = 30
	cardTrackWidth   = 10
	cardCasingWidth  = 18
	cardDotRadius    = 14
	cardDotCasing    = 5
	// Points closer than this to the last one drawn, in pixels, add nothing to the picture.
	cardMinimumStep = 1.5
	cardDPI         = 72
)

var (
	cardBackground = color.RGBA{R: 0xee, G: 0xf2, B: 0xf5, A: 0xff}
	cardBand       = color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	cardTitle      = color.RGBA{R: 0x1f, G: 0x29, B: 0x33, A: 0xff}
	cardSubtitle   = color.RGBA{R: 0x55, G: 0x5f, B: 0x6b, A: 0xff}
	cardTrack      = color.RGBA{R: 0x33, G: 0x88, B: 0xff, A: 0xff}
	cardCasing     = color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	cardStart      = color.RGBA{R: 0x2e, G: 0x7d, B: 0x32, A: 0xff}
	cardLast       = color.RGBA{R: 0xee, G: 0x00, B: 0x00, A: 0xff}
)

type cardPoint struct{ x, y float64 }

// mercator projects a location onto a square world of side 1, y down.
func mercator(point TourPoint) cardPoint {
	latitude := math.Max(-85, math.Min(85, point.Latitude)) * math.Pi / 180

	return cardPoint{
		x: (point.Longitude + 180) / 360,
		y: (1 - math.Log(math.Tan(latitude)+1/math.Cos(latitude))/math.Pi) / 2,
	}
}

// fitTrack projects the points into the area, keeping their shape, centred, and leaving out those
// too close to the last one kept to be seen.
func fitTrack(points []TourPoint, area image.Rectangle) []cardPoint {
	if len(points) == 0 {
		return nil
	}

	projected := make([]cardPoint, len(points))
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)

	for i, point := range points {
		projected[i] = mercator(point)
		minX, maxX = math.Min(minX, projected[i].x), math.Max(maxX, projected[i].x)
		minY, maxY = math.Min(minY, projected[i].y), math.Max(maxY, projected[i].y)
	}

	width, height := float64(area.Dx()), float64(area.Dy())

	scale := math.Inf(1)
	if maxX > minX {
		scale = width / (maxX - minX)
	}

	if maxY > minY {
		scale = math.Min(scale, height/(maxY-minY))
	}

	if math.IsInf(scale, 1) {
		scale = 0 // Every point is in the same place
	}

	offsetX := float64(area.Min.X) + (width-(maxX-minX)*scale)/2
	offsetY := float64(area.Min.Y) + (height-(maxY-minY)*scale)/2

	fitted := make([]cardPoint, 0, len(projected))

	for i, point := range projected {
		p := cardPoint{x: offsetX + (point.x-minX)*scale, y: offsetY + (point.y-minY)*scale}
		if i > 0 && i < len(projected)-1 &&
			math.Hypot(p.x-fitted[len(fitted)-1].x, p.y-fitted[len(fitted)-1].y) < cardMinimumStep {
			continue
		}

		fitted = append(fitted, p)
	}

	return fitted
}

// addCircle adds a circle to the rasterizer, turning the same way as the segments addStroke adds,
// so that where they overlap they don't cancel out.
func addCircle(r *vector.Rasterizer, centre cardPoint, radius float64) {
	const steps = 32

	r.MoveTo(float32(centre.x+radius), float32(centre.y))

	for i := 1; i <= steps; i++ {
		angle := -2 * math.Pi * float64(i) / steps
		r.LineTo(float32(centre.x+radius*math.Cos(angle)), float32(centre.y+radius*math.Sin(angle)))
	}

	r.ClosePath()
}

// addStroke adds the track as a line of the width with round ends and joins: a rectangle for each
// segment and a circle at each point.
func addStroke(r *vector.Rasterizer, track []cardPoint, width float64) {
	half := width / 2

	for i, p := range track {
		addCircle(r, p, half)

		if i == 0 {
			continue
		}

		previous := track[i-1]

		length := math.Hypot(p.x-previous.x, p.y-previous.y)
		if length == 0 {
			continue
		}

		// The normal, a quarter turn from the segment's direction
		nx, ny := -(p.y-previous.y)/length*half, (p.x-previous.x)/length*half

		r.MoveTo(float32(previous.x+nx), float32(previous.y+ny))
		r.LineTo(float32(p.x+nx), float32(p.y+ny))
		r.LineTo(float32(p.x-nx), float32(p.y-ny))
		r.LineTo(float32(previous.x-nx), float32(previous.y-ny))
		r.ClosePath()
	}
}

func fill(dst *image.RGBA, colour color.Color, add func(r *vector.Rasterizer)) {
	bounds := dst.Bounds()
	r := vector.NewRasterizer(bounds.Dx(), bounds.Dy())
	add(r)
	r.Draw(dst, bounds, image.NewUniform(colour), image.Point{})
}

//nolint:ireturn // It's what opentype.NewFace gives.
func cardFace(ttf []byte, size float64) (font.Face, error) {
	parsed, err := opentype.Parse(ttf)
	if err != nil {
		return nil, err
	}

	return opentype.NewFace(parsed, &opentype.FaceOptions{
		Size:    size,
		DPI:     cardDPI,
		Hinting: font.HintingFull,
	})
}

// fitText shortens the text with an ellipsis until it's no wider than the width.
func fitText(face font.Face, text string, width int) string {
	limit := fixed.I(width)
	if font.MeasureString(face, text) <= limit {
		return text
	}

	runes := []rune(text)
	for len(runes) > 0 {
		runes = runes[:len(runes)-1]

		shortened := string(runes) + "…"
		if font.MeasureString(face, shortened) <= limit {
			return shortened
		}
	}

	return ""
}

func drawText(dst *image.RGBA, face font.Face, colour color.Color, text string, x, baseline int) {
	drawer := font.Drawer{
		Dst:  dst,
		Src:  image.NewUniform(colour),
		Face: face,
		Dot:  fixed.P(x, baseline),
	}
	drawer.DrawString(text)
}

// formatTourPeriod says when a tour is, in UTC, as the card and the link's description show it:
// the page itself shows it in the viewer's own time.
func formatTourPeriod(from time.Time, to time.Time) string {
	from, to = from.UTC(), to.UTC()

	const (
		day  = "2 Jan 2006"
		hour = "15:04"
	)

	if from.Format(day) == to.Format(day) {
		return fmt.Sprintf("%s, %s – %s UTC", from.Format(day), from.Format(hour), to.Format(hour))
	}

	return fmt.Sprintf("%s %s – %s %s UTC",
		from.Format(day), from.Format(hour), to.Format(day), to.Format(hour))
}

func tourTitle(tour storedTour) string {
	if tour.Label == "" {
		return "Tour"
	}

	return tour.Label
}

// renderTourCard draws the tour's card as a PNG.
func renderTourCard(tour storedTour, points []TourPoint) ([]byte, error) {
	card := image.NewRGBA(image.Rect(0, 0, cardWidth, cardHeight))
	draw.Draw(card, card.Bounds(), image.NewUniform(cardBackground), image.Point{}, draw.Src)

	bandTop := cardHeight - cardBandHeight
	draw.Draw(card, image.Rect(0, bandTop, cardWidth, cardHeight),
		image.NewUniform(cardBand), image.Point{}, draw.Src)

	// Leave room for the casing and the dots at the edges
	inset := cardPadding + cardDotRadius + cardDotCasing
	track := fitTrack(points, image.Rect(inset, inset, cardWidth-inset, bandTop-inset))

	if len(track) > 0 {
		fill(card, cardCasing, func(r *vector.Rasterizer) { addStroke(r, track, cardCasingWidth) })
		fill(card, cardTrack, func(r *vector.Rasterizer) { addStroke(r, track, cardTrackWidth) })

		for _, dot := range []struct {
			at     cardPoint
			colour color.Color
		}{{track[0], cardStart}, {track[len(track)-1], cardLast}} {
			fill(card, cardCasing, func(r *vector.Rasterizer) {
				addCircle(r, dot.at, cardDotRadius+cardDotCasing)
			})
			fill(
				card,
				dot.colour,
				func(r *vector.Rasterizer) { addCircle(r, dot.at, cardDotRadius) },
			)
		}
	}

	titleFace, err := cardFace(gobold.TTF, cardTitleSize)
	if err != nil {
		return nil, err
	}

	subtitleFace, err := cardFace(goregular.TTF, cardSubtitleSize)
	if err != nil {
		return nil, err
	}

	textWidth := cardWidth - 2*cardPadding
	drawText(card, titleFace, cardTitle, fitText(titleFace, tourTitle(tour), textWidth),
		cardPadding, bandTop+70)
	drawText(card, subtitleFace, cardSubtitle,
		fitText(subtitleFace, formatTourPeriod(tour.From, tour.To), textWidth),
		cardPadding, bandTop+118)

	var encoded bytes.Buffer

	err = png.Encode(&encoded, card)
	if err != nil {
		return nil, err
	}

	return encoded.Bytes(), nil
}

// TourCardHandler is the picture shown with a tour's link.
func (env *Env) TourCardHandler(w http.ResponseWriter, r *http.Request) {
	setTourHeaders(w)

	tour, ok := env.lookUpTour(w, r)
	if !ok {
		return
	}

	points, err := env.getTourPoints(r.Context(), tour, time.Now())
	if err != nil {
		InternalError(r.Context(), err)
		http.Error(w, "Internal error", http.StatusInternalServerError)

		return
	}

	card, err := renderTourCard(tour, points)
	if err != nil {
		InternalError(r.Context(), err)
		http.Error(w, "Internal error", http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(card)
}
