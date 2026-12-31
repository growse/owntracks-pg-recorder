package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The points pages' templates name LocationWithMetadata's fields, so renaming
// one breaks them only when they're rendered.
func TestLocationTemplatesRender(t *testing.T) {
	t.Parallel()

	env := Env{}
	env.BuildRoutes(&Configuration{})

	locations := []LocationWithMetadata{{
		ID:        8687441,
		Timestamp: time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC),
		Accuracy:  10,
		LatLng:    "51.5,-0.1",
		Geocoding: "Somewhere",
		Distance:  12,
		Speed:     3,
	}}

	for _, name := range []string{"points.gohtml", "inaccurateLocations.gohtml"} {
		recorder := httptest.NewRecorder()
		env.respondHTML(recorder, name, map[string]any{"date": "2026-12-31", resultsKey: locations})

		if recorder.Code != http.StatusOK {
			t.Errorf("%s: status %d: %s", name, recorder.Code, recorder.Body.String())
		}

		if !strings.Contains(recorder.Body.String(), "/points/8687441") {
			t.Errorf("%s: no link to delete the point", name)
		}
	}
}
