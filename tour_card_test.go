package main

import (
	"bytes"
	"image"
	"image/png"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var cardTestTour = storedTour{
	UUID:   "0b6f4c5e-8d2a-4f1e-9c3b-7a5d6e8f9a0b",
	User:   testUser,
	Device: testDevice,
	Label:  "Walk along the South Bank",
	From:   time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC),
	To:     time.Date(2027, 1, 1, 14, 30, 0, 0, time.UTC),
}

// A walk from Westminster Bridge to Tower Bridge.
var cardTestPoints = []TourPoint{
	{Latitude: 51.5007, Longitude: -0.1218},
	{Latitude: 51.5033, Longitude: -0.1195},
	{Latitude: 51.5072, Longitude: -0.1145},
	{Latitude: 51.5081, Longitude: -0.1050},
	{Latitude: 51.5076, Longitude: -0.0990},
	{Latitude: 51.5065, Longitude: -0.0880},
	{Latitude: 51.5055, Longitude: -0.0754},
}

func TestFormatTourPeriod(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "1 Jan 2027, 10:00 – 14:30 UTC",
		formatTourPeriod(cardTestTour.From, cardTestTour.To))
	assert.Equal(t, "1 Jan 2027 10:00 – 3 Jan 2027 09:15 UTC",
		formatTourPeriod(cardTestTour.From, time.Date(2027, 1, 3, 9, 15, 0, 0, time.UTC)))
}

func TestTheTrackFillsTheAreaKeepingItsShape(t *testing.T) {
	t.Parallel()

	area := image.Rect(100, 100, 1100, 400)
	track := fitTrack(cardTestPoints, area)

	require.Len(t, track, len(cardTestPoints))

	minX, maxX := math.Inf(1), math.Inf(-1)
	minY, maxY := math.Inf(1), math.Inf(-1)

	for _, p := range track {
		minX, maxX = math.Min(minX, p.x), math.Max(maxX, p.x)
		minY, maxY = math.Min(minY, p.y), math.Max(maxY, p.y)
	}

	// It's wider than it's tall, so it spans the width and is centred up and down
	assert.InDelta(t, 100, minX, 0.01)
	assert.InDelta(t, 1100, maxX, 0.01)
	assert.InDelta(t, 250, (minY+maxY)/2, 0.01)
	assert.Less(t, maxY-minY, 300.0)

	// North is up
	assert.Greater(t, track[0].y, track[2].y)
}

func TestATrackThatStaysPutIsADotInTheMiddle(t *testing.T) {
	t.Parallel()

	point := TourPoint{Latitude: 51.5, Longitude: -0.1}
	track := fitTrack([]TourPoint{point, point, point}, image.Rect(0, 0, 200, 100))

	require.Len(t, track, 2) // The first and the last
	assert.Equal(t, cardPoint{x: 100, y: 50}, track[0])
	assert.Equal(t, track[0], track[1])
}

func TestTourCardsAreDrawn(t *testing.T) {
	t.Parallel()

	long := cardTestTour
	long.Label = strings.Repeat("A very long label for a tour ", 5)

	for name, test := range map[string]struct {
		tour   storedTour
		points []TourPoint
	}{
		"walk":      {cardTestTour, cardTestPoints},
		"no points": {storedTour{From: cardTestTour.From, To: cardTestTour.To}, nil},
		"one point": {cardTestTour, cardTestPoints[:1]},
		"long":      {long, cardTestPoints},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			card, err := renderTourCard(test.tour, test.points)
			require.NoError(t, err)

			decoded, err := png.Decode(bytes.NewReader(card))
			require.NoError(t, err)
			assert.Equal(t, image.Rect(0, 0, cardWidth, cardHeight), decoded.Bounds())

			// To look at them: CARD_DIR=/somewhere go test -run TestTourCardsAreDrawn
			if dir := os.Getenv("CARD_DIR"); dir != "" {
				path := filepath.Join(dir, name+".png")
				//nolint:gosec // The developer's own directory
				err = os.WriteFile(path, card, 0o600)
				require.NoError(t, err)
			}
		})
	}
}

func TestTheTourPageHasACard(t *testing.T) {
	t.Parallel()

	env := Env{configuration: &Configuration{TourURLPrefix: "https://example.com/"}}
	env.BuildRoutes(env.configuration)

	recorder := httptest.NewRecorder()
	env.respondHTML(recorder, "tour.gohtml", env.tourPageData(cardTestTour))

	body := recorder.Body.String()
	assert.Contains(
		t,
		body,
		`<meta property="og:image" content="https://example.com/view/`+cardTestTour.UUID+`/card.png">`,
	)
	assert.Contains(t, body, `<meta property="og:title" content="Walk along the South Bank">`)
	assert.Contains(
		t,
		body,
		`<meta property="og:description" content="1 Jan 2027, 10:00 – 14:30 UTC">`,
	)
	assert.Contains(t, body, `<meta name="twitter:card" content="summary_large_image">`)
}
