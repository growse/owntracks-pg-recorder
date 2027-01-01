package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tourUnderWay() storedTour {
	now := time.Now()

	return storedTour{
		UUID:   "abc",
		User:   testUser,
		Device: testDevice,
		From:   now.Add(-time.Hour),
		To:     now.Add(time.Hour),
	}
}

func locationAt(timestamp time.Time) MQTTMsg {
	return MQTTMsg{
		User:            testUser,
		Device:          testDevice,
		Latitude:        51.5,
		Longitude:       -0.1,
		Accuracy:        10,
		DeviceTimestamp: timestamp,
	}
}

func watchTour(t *testing.T, env *Env, tour storedTour) *websocket.Conn {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.streamTour(w, r, tour)
	}))
	t.Cleanup(server.Close)

	conn, response, err := websocket.DefaultDialer.Dial(
		"ws"+strings.TrimPrefix(server.URL, "http"), nil,
	)
	require.NoError(t, err)

	_ = response.Body.Close()

	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	return conn
}

func TestATourUnderWayIsSentOnlyItsOwnLocations(t *testing.T) {
	env := &Env{}
	tour := tourUnderWay()
	conn := watchTour(t, env, tour)

	otherUser := locationAt(time.Now())
	otherUser.User = "bob"
	env.tours.publish(otherUser)

	otherDevice := locationAt(time.Now())
	otherDevice.Device = "tablet"
	env.tours.publish(otherDevice)

	env.tours.publish(locationAt(tour.From.Add(-time.Minute)))
	env.tours.publish(locationAt(tour.To.Add(time.Minute)))

	expected := locationAt(time.Now())
	env.tours.publish(expected)

	// The first to arrive is the only one that's on the tour
	var point TourPoint
	require.NoError(t, conn.ReadJSON(&point))
	assert.Equal(t, TourPoint{
		Latitude:  51.5,
		Longitude: -0.1,
		Accuracy:  10,
		Timestamp: expected.DeviceTimestamp.Unix(),
	}, point)
}

func TestWatchingStopsWhenTheTourIsDeleted(t *testing.T) {
	env := &Env{}
	conn := watchTour(t, env, tourUnderWay())

	env.tours.end("another")
	env.tours.end("abc")

	_, _, err := conn.ReadMessage()
	assert.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "got %v", err)
}

func TestWatchingStopsWhenTheTourIsOver(t *testing.T) {
	tour := tourUnderWay()
	tour.To = time.Now().Add(500 * time.Millisecond)

	conn := watchTour(t, &Env{}, tour)

	_, _, err := conn.ReadMessage()
	assert.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "got %v", err)
}

func TestATourThatIsntUnderWayCantBeWatched(t *testing.T) {
	now := time.Now()

	for name, tour := range map[string]storedTour{
		"over":        {From: now.Add(-2 * time.Hour), To: now.Add(-time.Hour)},
		"not started": {From: now.Add(time.Hour), To: now.Add(2 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			env := &Env{}
			w := httptest.NewRecorder()
			env.streamTour(w, httptest.NewRequest(http.MethodGet, "/", nil), tour)
			assert.Equal(t, http.StatusConflict, w.Code)
			assert.Empty(t, env.tours.subscribers)
		})
	}
}

func TestWhoeverStopsWatchingIsForgotten(t *testing.T) {
	env := &Env{}
	conn := watchTour(t, env, tourUnderWay())
	require.NoError(t, conn.Close())

	assert.Eventually(t, func() bool {
		env.tours.mu.Lock()
		defer env.tours.mu.Unlock()

		return len(env.tours.subscribers) == 0
	}, 5*time.Second, 10*time.Millisecond)
}

func TestPublishingDoesntWaitForASlowSubscriber(t *testing.T) {
	hub := &tourHub{}
	subscriber := hub.subscribe(tourUnderWay())

	for range tourLiveBuffer + 1 {
		hub.publish(locationAt(time.Now()))
	}

	assert.Len(t, subscriber.points, tourLiveBuffer)
}
