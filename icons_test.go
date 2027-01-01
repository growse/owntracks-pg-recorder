package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIconsAreServed(t *testing.T) {
	env := Env{configuration: &Configuration{}}
	router := env.BuildRoutes(&Configuration{})

	for path, contentType := range map[string]string{
		"/favicon.ico":   "image/x-icon",
		"/view/icon.png": "image/png",
	} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, contentType, w.Header().Get("Content-Type"))
			assert.Equal(t, contentType, http.DetectContentType(w.Body.Bytes()))
		})
	}
}

func TestPagesHaveTheIcon(t *testing.T) {
	env := Env{configuration: &Configuration{}}
	env.BuildRoutes(&Configuration{})

	for name, data := range map[string]any{
		"tour.gohtml":  env.tourPageData(tourUnderWay()),
		"place.gohtml": nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			env.respondHTML(w, name, data)
			assert.Contains(t, w.Body.String(), `<link rel="icon" href="/view/icon.png"`)
		})
	}
}
