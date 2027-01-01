package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/go-chi/chi/v5"
)

// Tours are windows of a device's locations, shared with anyone who has their unguessable URL. The
// protocol is the OwnTracks Recorder's (https://owntracks.org/booklet/features/tours/): a device
// publishes a request message, usually to its own topic with "/request" on the end, and the reply
// goes to its "/cmd" topic.

const (
	requestType         = "request"
	tourRequest         = "tour"
	toursRequest        = "tours"
	untourRequest       = "untour"
	requestTopicSuffix  = "/request"
	commandTopicSuffix  = "/cmd"
	tourPublishTimeout  = 10 * time.Second
	tourDatabaseTimeout = 5 * time.Second
)

var errTourNotFound = errors.New("tour not found")

var uuidPattern = regexp.MustCompile(
	`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`,
)

//nolint:tagliatelle
type requestMessage struct {
	Type    string       `json:"_type"`
	Request string       `json:"request"`
	Tour    *tourDetails `json:"tour"`
	UUID    string       `json:"uuid"`
}

type tourDetails struct {
	Label string `json:"label"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// Tour is a tour as devices are told about it.
type Tour struct {
	Label string `json:"label"`
	From  string `json:"from"`
	To    string `json:"to"`
	UUID  string `json:"uuid"`
	URL   string `json:"url"`
}

//nolint:tagliatelle
type tourCreatedResponse struct {
	Type    string `json:"_type"`
	Action  string `json:"action"`
	Request string `json:"request"`
	Status  int    `json:"status"`
	Tour    *Tour  `json:"tour,omitempty"`
	Error   string `json:"error,omitempty"`
}

//nolint:tagliatelle
type toursListResponse struct {
	Type    string `json:"_type"`
	Action  string `json:"action"`
	Request string `json:"request"`
	Tours   []Tour `json:"tours"`
	NTours  int    `json:"ntours"`
}

type storedTour struct {
	UUID   string
	User   string
	Device string
	Label  string
	From   time.Time
	To     time.Time
}

// deviceFromRequestTopic gives the device's own topic, then its user and device, from the topic a
// request was published on, and whether there were a user and device in it.
func deviceFromRequestTopic(topic string) (string, string, string, bool) {
	deviceTopic := strings.TrimSuffix(topic, requestTopicSuffix)

	parts := strings.Split(deviceTopic, "/")
	if len(parts) < 2 || parts[len(parts)-1] == "" || parts[len(parts)-2] == "" {
		return "", "", "", false
	}

	return deviceTopic, parts[len(parts)-2], parts[len(parts)-1], true
}

// parseTourTime reads a tour's from or to: ISO 8601, as iOS sends it, or without a zone, taken as
// UTC, as in the Recorder's documentation.
func parseTourTime(value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, value)
	if err == nil {
		return t.UTC(), nil
	}

	t, err = time.ParseInLocation("2006-01-02T15:04:05", value, time.UTC)
	if err != nil {
		return time.Time{}, fmt.Errorf("not an ISO 8601 time: %q", value)
	}

	return t, nil
}

func formatTourTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// tourURLPrefix is where tours are viewed from, without a trailing slash.
func (env *Env) tourURLPrefix() string {
	prefix := env.configuration.TourURLPrefix
	if prefix == "" && env.configuration.Domain != "" {
		prefix = "https://" + env.configuration.Domain
	}

	return strings.TrimRight(prefix, "/")
}

func (env *Env) tourFromStored(tour storedTour) Tour {
	return Tour{
		Label: tour.Label,
		From:  formatTourTime(tour.From),
		To:    formatTourTime(tour.To),
		UUID:  tour.UUID,
		URL:   env.tourURLPrefix() + "/view/" + tour.UUID,
	}
}

// handleRequestMessage answers a device's request about its tours.
func (env *Env) handleRequestMessage(
	ctx context.Context,
	client mqtt.Client,
	topic string,
	payload []byte,
) {
	deviceTopic, user, device, ok := deviceFromRequestTopic(topic)
	if !ok {
		slog.With("topic", topic).WarnContext(ctx, "Request on a topic with no user and device")

		return
	}

	var request requestMessage

	err := json.Unmarshal(payload, &request)
	if err != nil {
		slog.With("err", err).With("topic", topic).ErrorContext(ctx, "Error decoding request")

		return
	}

	log := slog.With("user", user).With("device", device).With("request", request.Request)

	var response any

	switch request.Request {
	case tourRequest:
		response = env.createTourResponse(ctx, user, device, request.Tour)
	case toursRequest:
		response, err = env.listToursResponse(ctx, user, device)
		if err != nil {
			log.With("err", err).ErrorContext(ctx, "Unable to list tours")

			return
		}
	case untourRequest:
		// The Recorder doesn't answer an untour: devices ask for the list again to see it's gone.
		err = env.deleteTour(ctx, request.UUID, user, device)
		if err != nil {
			log.With("err", err).
				With("uuid", request.UUID).
				WarnContext(ctx, "Unable to delete tour")
		} else {
			log.With("uuid", request.UUID).InfoContext(ctx, "Deleted tour")
		}

		return
	default:
		log.InfoContext(ctx, "Skipping unknown request")

		return
	}

	env.publishResponse(ctx, client, deviceTopic+commandTopicSuffix, response)
}

func (env *Env) createTourResponse(
	ctx context.Context,
	user string,
	device string,
	request *tourDetails,
) tourCreatedResponse {
	response := tourCreatedResponse{
		Type:    "cmd",
		Action:  "response",
		Request: tourRequest,
		Status:  http.StatusOK,
	}

	from, to, err := validateTourRequest(request)
	if err != nil {
		response.Status = http.StatusBadRequest
		response.Error = err.Error()

		return response
	}

	tour, err := env.createTour(ctx, user, device, request.Label, from, to)
	if err != nil {
		slog.With("err", err).With("user", user).With("device", device).
			ErrorContext(ctx, "Unable to create tour")

		response.Status = http.StatusInternalServerError
		response.Error = "unable to create tour"

		return response
	}

	slog.With("user", user).With("device", device).With("uuid", tour.UUID).
		InfoContext(ctx, "Created tour")

	created := env.tourFromStored(tour)
	response.Tour = &created

	return response
}

func validateTourRequest(request *tourDetails) (time.Time, time.Time, error) {
	if request == nil {
		return time.Time{}, time.Time{}, errors.New("no tour in request")
	}

	from, err := parseTourTime(request.From)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("from: %w", err)
	}

	to, err := parseTourTime(request.To)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("to: %w", err)
	}

	if !to.After(from) {
		return time.Time{}, time.Time{}, errors.New("to must be after from")
	}

	return from, to, nil
}

func (env *Env) listToursResponse(
	ctx context.Context,
	user string,
	device string,
) (toursListResponse, error) {
	stored, err := env.listTours(ctx, user, device)
	if err != nil {
		return toursListResponse{}, err
	}

	tours := make([]Tour, 0, len(stored))
	for _, tour := range stored {
		tours = append(tours, env.tourFromStored(tour))
	}

	return toursListResponse{
		Type:    "cmd",
		Action:  "response",
		Request: toursRequest,
		Tours:   tours,
		NTours:  len(tours),
	}, nil
}

func (env *Env) publishResponse(
	ctx context.Context,
	client mqtt.Client,
	topic string,
	response any,
) {
	payload, err := json.Marshal(response)
	if err != nil {
		slog.With("err", err).ErrorContext(ctx, "Unable to encode response")

		return
	}

	token := client.Publish(topic, 1, false, payload)
	if !token.WaitTimeout(tourPublishTimeout) {
		slog.With("topic", topic).ErrorContext(ctx, "Timed out publishing response")

		return
	}

	if token.Error() != nil {
		slog.With("err", token.Error()).
			With("topic", topic).
			ErrorContext(ctx, "Unable to publish response")

		return
	}

	slog.With("topic", topic).InfoContext(ctx, "Published response")
}

func (env *Env) createTour(
	ctx context.Context,
	user string,
	device string,
	label string,
	from time.Time,
	to time.Time,
) (storedTour, error) {
	if env.database == nil {
		return storedTour{}, errors.New("no database connection available")
	}

	ctx, cancel := context.WithTimeout(ctx, tourDatabaseTimeout)
	defer cancel()

	tour := storedTour{User: user, Device: device, Label: label, From: from, To: to}

	err := env.database.QueryRowContext(
		ctx,
		`insert into tours ("user", device, label, from_time, to_time)
values ($1, $2, $3, $4, $5)
returning uuid`,
		user, device, label, from, to,
	).Scan(&tour.UUID)

	return tour, err
}

func (env *Env) listTours(ctx context.Context, user string, device string) ([]storedTour, error) {
	if env.database == nil {
		return nil, errors.New("no database connection available")
	}

	ctx, cancel := context.WithTimeout(ctx, tourDatabaseTimeout)
	defer cancel()

	rows, err := env.database.QueryContext(
		ctx,
		`select uuid, "user", device, label, from_time, to_time
from tours
where "user" = $1
  and device = $2
order by from_time desc`,
		user, device,
	)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	var tours []storedTour

	for rows.Next() {
		var tour storedTour

		err = rows.Scan(&tour.UUID, &tour.User, &tour.Device, &tour.Label, &tour.From, &tour.To)
		if err != nil {
			return nil, err
		}

		tours = append(tours, tour)
	}

	return tours, rows.Err()
}

func (env *Env) getTour(ctx context.Context, uuid string) (storedTour, error) {
	if !uuidPattern.MatchString(uuid) {
		return storedTour{}, errTourNotFound
	}

	if env.database == nil {
		return storedTour{}, errors.New("no database connection available")
	}

	ctx, cancel := context.WithTimeout(ctx, tourDatabaseTimeout)
	defer cancel()

	var tour storedTour

	err := env.database.QueryRowContext(
		ctx,
		`select uuid, "user", device, label, from_time, to_time from tours where uuid = $1`,
		uuid,
	).Scan(&tour.UUID, &tour.User, &tour.Device, &tour.Label, &tour.From, &tour.To)
	if errors.Is(err, sql.ErrNoRows) {
		return storedTour{}, errTourNotFound
	}

	return tour, err
}

// deleteTour deletes a tour, if it's one of the device's own.
func (env *Env) deleteTour(ctx context.Context, uuid string, user string, device string) error {
	if !uuidPattern.MatchString(uuid) {
		return errTourNotFound
	}

	if env.database == nil {
		return errors.New("no database connection available")
	}

	ctx, cancel := context.WithTimeout(ctx, tourDatabaseTimeout)
	defer cancel()

	result, err := env.database.ExecContext(
		ctx,
		`delete from tours where uuid = $1 and "user" = $2 and device = $3`,
		uuid, user, device,
	)
	if err != nil {
		return err
	}

	deleted, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if deleted == 0 {
		return errTourNotFound
	}

	env.tours.end(strings.ToLower(uuid))

	return nil
}

// TourPoint is a location on a tour, as the tour's page draws it.
type TourPoint struct {
	Latitude  float64 `json:"lat"`
	Longitude float64 `json:"lon"`
	Accuracy  float64 `json:"acc"`
	Timestamp int64   `json:"tst"`
}

type tourLocations struct {
	Label  string      `json:"label"`
	From   string      `json:"from"`
	To     string      `json:"to"`
	Points []TourPoint `json:"points"`
}

// getTourPoints are the device's locations within the tour, oldest first.
func (env *Env) getTourPoints(
	ctx context.Context,
	tour storedTour,
	now time.Time,
) ([]TourPoint, error) {
	to := tour.To
	if now.Before(to) {
		to = now
	}

	points := []TourPoint{}

	if !to.After(tour.From) {
		return points, nil
	}

	if env.database == nil {
		return nil, errors.New("no database connection available")
	}

	ctx, cancel := context.WithTimeout(ctx, tourDatabaseTimeout)
	defer cancel()

	rows, err := env.database.QueryContext(
		ctx,
		`select ST_Y(point::geometry), ST_X(point::geometry), coalesce(accuracy, 0), devicetimestamp
from locations
where "user" = $1
  and device = $2
  and devicetimestamp >= $3
  and devicetimestamp <= $4
order by devicetimestamp asc`,
		tour.User, tour.Device, tour.From, to,
	)
	if err != nil {
		return nil, err
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			point     TourPoint
			timestamp time.Time
		)

		err = rows.Scan(&point.Latitude, &point.Longitude, &point.Accuracy, &timestamp)
		if err != nil {
			return nil, err
		}

		point.Timestamp = timestamp.Unix()
		points = append(points, point)
	}

	return points, rows.Err()
}

// Tour pages are for anyone with the link, but only them: keep them out of caches, search engines
// and other sites' referrer logs.
func setTourHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func (env *Env) lookUpTour(w http.ResponseWriter, r *http.Request) (storedTour, bool) {
	tour, err := env.getTour(r.Context(), chi.URLParam(r, "uuid"))
	if errors.Is(err, errTourNotFound) {
		http.NotFound(w, r)

		return storedTour{}, false
	}

	if err != nil {
		InternalError(r.Context(), err)
		http.Error(w, "Internal error", http.StatusInternalServerError)

		return storedTour{}, false
	}

	return tour, true
}

// TourHandler is the page that shows a tour.
func (env *Env) TourHandler(w http.ResponseWriter, r *http.Request) {
	setTourHeaders(w)

	tour, ok := env.lookUpTour(w, r)
	if !ok {
		return
	}

	env.respondHTML(w, "tour.gohtml", env.tourPageData(tour))
}

func (env *Env) tourPageData(tour storedTour) map[string]any {
	// Whatever fetches the link to show it needs the card's whole URL
	pageURL := env.tourFromStored(tour).URL

	return map[string]any{
		"label":         tour.Label,
		"title":         tourTitle(tour),
		"period":        formatTourPeriod(tour.From, tour.To),
		"locationsPath": "/view/" + tour.UUID + "/locations",
		"livePath":      "/view/" + tour.UUID + "/ws",
		"pageURL":       pageURL,
		"cardURL":       pageURL + "/card.png",
		"cardWidth":     cardWidth,
		"cardHeight":    cardHeight,
	}
}

// TourLocationsHandler gives the locations the tour's page draws.
func (env *Env) TourLocationsHandler(w http.ResponseWriter, r *http.Request) {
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

	respondJSON(w, tourLocations{
		Label:  tour.Label,
		From:   formatTourTime(tour.From),
		To:     formatTourTime(tour.To),
		Points: points,
	})
}
