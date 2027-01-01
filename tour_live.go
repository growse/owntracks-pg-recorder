package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// While a tour is under way, its page is sent the device's locations as they're recorded, over a
// WebSocket. The page still fetches them all every so often, so one that's missed here is only late.

const (
	tourLiveBuffer       = 16
	tourLiveWriteTimeout = 10 * time.Second
	tourLivePingInterval = 30 * time.Second
	// Longer than the ping interval, to allow for a pong that's slow or lost.
	tourLiveReadTimeout = 75 * time.Second
	tourLiveReadLimit   = 512
)

// Any origin will do: there are no cookies to abuse, and whoever has the tour's URL may see it.
var tourLiveUpgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin:     func(_ *http.Request) bool { return true },
}

type tourSubscriber struct {
	tour   storedTour
	points chan TourPoint
	// ended is closed when the tour is deleted.
	ended chan struct{}
}

// tourHub passes locations on to the tours being watched. Its zero value is ready to use.
type tourHub struct {
	mu          sync.Mutex
	subscribers map[*tourSubscriber]struct{}
}

func (h *tourHub) subscribe(tour storedTour) *tourSubscriber {
	subscriber := &tourSubscriber{
		tour:   tour,
		points: make(chan TourPoint, tourLiveBuffer),
		ended:  make(chan struct{}),
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.subscribers == nil {
		h.subscribers = make(map[*tourSubscriber]struct{})
	}

	h.subscribers[subscriber] = struct{}{}

	return subscriber
}

func (h *tourHub) unsubscribe(subscriber *tourSubscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.subscribers, subscriber)
}

// publish sends a location to whoever is watching a tour it's on. It never blocks: a subscriber
// that isn't keeping up misses it.
func (h *tourHub) publish(location MQTTMsg) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for subscriber := range h.subscribers {
		if !subscriber.tour.includes(location) {
			continue
		}

		select {
		case subscriber.points <- TourPoint{
			Latitude:  location.Latitude,
			Longitude: location.Longitude,
			Accuracy:  float64(location.Accuracy),
			Timestamp: location.DeviceTimestamp.Unix(),
		}:
		default:
		}
	}
}

// end stops sending a tour that's been deleted.
func (h *tourHub) end(uuid string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for subscriber := range h.subscribers {
		if subscriber.tour.UUID == uuid {
			close(subscriber.ended)
			delete(h.subscribers, subscriber)
		}
	}
}

func (tour storedTour) includes(location MQTTMsg) bool {
	return location.User == tour.User &&
		location.Device == tour.Device &&
		!location.DeviceTimestamp.Before(tour.From) &&
		!location.DeviceTimestamp.After(tour.To)
}

func (tour storedTour) underWay(now time.Time) bool {
	return !now.Before(tour.From) && now.Before(tour.To)
}

// TourLiveHandler sends a tour's locations as they're recorded, until it ends.
func (env *Env) TourLiveHandler(w http.ResponseWriter, r *http.Request) {
	setTourHeaders(w)

	tour, ok := env.lookUpTour(w, r)
	if !ok {
		return
	}

	env.streamTour(w, r, tour)
}

func (env *Env) streamTour(w http.ResponseWriter, r *http.Request, tour storedTour) {
	if !tour.underWay(time.Now()) {
		http.Error(w, "The tour isn't under way", http.StatusConflict)

		return
	}

	// Before the upgrade, so that nothing recorded once the page is connected is missed
	subscriber := env.tours.subscribe(tour)
	defer env.tours.unsubscribe(subscriber)

	conn, err := tourLiveUpgrader.Upgrade(w, r, nil)
	if err != nil {
		// Upgrade has already replied
		slog.With("err", err).WarnContext(r.Context(), "Failed to upgrade tour to websocket")

		return
	}

	defer func() { _ = conn.Close() }()

	// The server no longer cancels the request's context once the connection is a WebSocket
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	go func() {
		defer cancel()

		discardMessages(conn)
	}()

	err = sendTourPoints(ctx, conn, subscriber)
	if err != nil {
		slog.With("err", err).DebugContext(ctx, "Tour websocket closed")
	}
}

// discardMessages reads until the connection is closed or stops answering pings. The page sends
// nothing, but pongs and closes are only handled while reading.
func discardMessages(conn *websocket.Conn) {
	conn.SetReadLimit(tourLiveReadLimit)

	extend := func(string) error {
		return conn.SetReadDeadline(time.Now().Add(tourLiveReadTimeout))
	}
	conn.SetPongHandler(extend)

	err := extend("")
	for err == nil {
		_, _, err = conn.ReadMessage()
	}
}

func sendTourPoints(ctx context.Context, conn *websocket.Conn, subscriber *tourSubscriber) error {
	pings := time.NewTicker(tourLivePingInterval)
	defer pings.Stop()

	over := time.NewTimer(time.Until(subscriber.tour.To))
	defer over.Stop()

	for {
		var err error

		select {
		case <-ctx.Done():
			return nil
		case <-subscriber.ended:
			return closeTour(conn)
		case <-over.C:
			return closeTour(conn)
		case point := <-subscriber.points:
			err = conn.SetWriteDeadline(time.Now().Add(tourLiveWriteTimeout))
			if err == nil {
				err = conn.WriteJSON(point)
			}
		case <-pings.C:
			err = conn.WriteControl(
				websocket.PingMessage, nil, time.Now().Add(tourLiveWriteTimeout),
			)
		}

		if err != nil {
			return err
		}
	}
}

func closeTour(conn *websocket.Conn) error {
	return conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, "The tour has ended"),
		time.Now().Add(tourLiveWriteTimeout),
	)
}
