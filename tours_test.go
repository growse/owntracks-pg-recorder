package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type publishedMessage struct {
	topic   string
	payload []byte
}

// recordingMQTTClient records what's published to it. Anything else it's asked panics.
type recordingMQTTClient struct {
	mqtt.Client

	published []publishedMessage
}

//nolint:ireturn // It's mqtt.Client's.
func (c *recordingMQTTClient) Publish(topic string, _ byte, _ bool, payload any) mqtt.Token {
	bytes, ok := payload.([]byte)
	if !ok {
		panic("payload is not bytes")
	}

	c.published = append(c.published, publishedMessage{topic: topic, payload: bytes})

	return completedToken{}
}

type completedToken struct{}

func (completedToken) Wait() bool                     { return true }
func (completedToken) WaitTimeout(time.Duration) bool { return true }
func (completedToken) Done() <-chan struct{} {
	done := make(chan struct{})
	close(done)

	return done
}
func (completedToken) Error() error { return nil }

const (
	testUser        = "alice"
	testDevice      = "phone"
	testDeviceTopic = "owntracks/alice/phone"
)

func TestDeviceFromRequestTopic(t *testing.T) {
	tests := []struct {
		topic       string
		deviceTopic string
		user        string
		device      string
		ok          bool
	}{
		{testDeviceTopic + "/request", testDeviceTopic, testUser, testDevice, true},
		{testDeviceTopic, testDeviceTopic, testUser, testDevice, true},
		{"custom/base/alice/phone/request", "custom/base/alice/phone", testUser, testDevice, true},
		{"request", "", "", "", false},
		{"owntracks//request", "", "", "", false},
	}

	for _, test := range tests {
		t.Run(test.topic, func(t *testing.T) {
			deviceTopic, user, device, ok := deviceFromRequestTopic(test.topic)
			assert.Equal(t, test.ok, ok)
			assert.Equal(t, test.deviceTopic, deviceTopic)
			assert.Equal(t, test.user, user)
			assert.Equal(t, test.device, device)
		})
	}
}

func TestParseTourTime(t *testing.T) {
	expected := time.Date(2022, 8, 1, 5, 35, 58, 0, time.UTC)

	for _, value := range []string{
		"2022-08-01T05:35:58Z",
		"2022-08-01T07:35:58+02:00",
		"2022-08-01T05:35:58",
	} {
		t.Run(value, func(t *testing.T) {
			parsed, err := parseTourTime(value)
			require.NoError(t, err)
			assert.True(t, expected.Equal(parsed), "got %v", parsed)
			assert.Equal(t, time.UTC, parsed.Location())
		})
	}

	_, err := parseTourTime("yesterday")
	assert.Error(t, err)
}

func TestValidateTourRequest(t *testing.T) {
	_, _, err := validateTourRequest(nil)
	require.Error(t, err)

	_, _, err = validateTourRequest(
		&tourDetails{From: "2022-08-02T00:00:00Z", To: "2022-08-01T00:00:00Z"},
	)
	require.Error(t, err)

	from, to, err := validateTourRequest(
		&tourDetails{Label: "Trip", From: "2022-08-01T00:00:00Z", To: "2022-08-02T00:00:00Z"},
	)
	require.NoError(t, err)
	assert.Equal(t, 24*time.Hour, to.Sub(from))
}

func TestTourURLPrefix(t *testing.T) {
	env := Env{configuration: &Configuration{Domain: "example.com"}}
	assert.Equal(t, "https://example.com", env.tourURLPrefix())

	env.configuration.TourURLPrefix = "https://tours.example.com/recorder/"
	assert.Equal(t, "https://tours.example.com/recorder", env.tourURLPrefix())

	assert.Equal(t,
		"https://tours.example.com/recorder/view/abc",
		env.tourFromStored(storedTour{UUID: "abc"}).URL,
	)
}

func TestAnInvalidTourRequestIsAnsweredWithWhy(t *testing.T) {
	env := Env{configuration: &Configuration{}}
	client := &recordingMQTTClient{}

	env.handleRequestMessage(
		context.Background(),
		client,
		testDeviceTopic+"/request",
		[]byte(
			`{"_type":"request","request":"tour","tour":{"label":"x","from":"later","to":"sooner"}}`,
		),
	)

	require.Len(t, client.published, 1)
	assert.Equal(t, testDeviceTopic+"/cmd", client.published[0].topic)

	var response map[string]any
	require.NoError(t, json.Unmarshal(client.published[0].payload, &response))
	assert.Equal(t, "cmd", response["_type"])
	assert.Equal(t, "response", response["action"])
	assert.Equal(t, "tour", response["request"])
	assert.InDelta(t, http.StatusBadRequest, response["status"], 0)
	assert.NotEmpty(t, response["error"])
	assert.NotContains(t, response, "tour")
}

func TestAnUntourForATourThatIsntThereIsNotAnswered(t *testing.T) {
	env := Env{configuration: &Configuration{}}
	client := &recordingMQTTClient{}

	env.handleRequestMessage(
		context.Background(),
		client,
		testDeviceTopic+"/request",
		[]byte(`{"_type":"request","request":"untour","uuid":"not-a-uuid"}`),
	)

	assert.Empty(t, client.published)
}

func TestTheTourPageOfATourThatIsntThereIsNotFound(t *testing.T) {
	env := Env{configuration: &Configuration{}}
	router := env.BuildRoutes(&Configuration{})

	for _, path := range []string{"/view/not-a-uuid", "/view/not-a-uuid/locations"} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			assert.Equal(t, http.StatusNotFound, w.Code)
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		})
	}
}
