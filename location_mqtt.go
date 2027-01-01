package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/lib/pq"
)

const (
	mqttDisconnectTimeoutMs = 250
	mqttRetryInterval       = 10 * time.Second
	requestsClientIDSuffix  = "-requests"
	// What a SUBACK says for a topic the broker refused.
	subackFailure = 0x80
)

var (
	errSubscriptionRefused = errors.New("the broker refused the subscription")
	errSubscribeTimedOut   = errors.New("timed out subscribing")
)

//nolint:tagliatelle,tagalign
type MQTTMsg struct {
	MessageID            *string            `json:"_id"`
	Type                 string             `json:"_type" binding:"required"`
	TrackerID            string             `json:"tid"`
	Accuracy             float32            `json:"acc"`
	VerticalAccuracy     float32            `json:"vac"`
	Battery              int                `json:"batt"`
	Connection           string             `json:"conn"`
	Doze                 ConvertibleBoolean `json:"doze"`
	Latitude             float64            `json:"lat"`
	Longitude            float64            `json:"lon"`
	Speed                float32            `json:"vel"`
	Altitude             float32            `json:"alt"`
	Course               int                `json:"cog"`
	DeviceTimestampAsInt int64              `json:"tst"   binding:"required"`
	DeviceTimestamp      time.Time
	User                 string
	Device               string
}

// slogMQTTAdapter adapts slog to mqtt.Logger interface.
type slogMQTTAdapter struct{}

func (s slogMQTTAdapter) Println(v ...any) {
	slog.ErrorContext(context.Background(), fmt.Sprint(v...))
}

func (s slogMQTTAdapter) Printf(format string, v ...any) {
	slog.ErrorContext(context.Background(), fmt.Sprintf(format, v...))
}

// mqttClientSpec is one of the recorder's MQTT clients: what it subscribes to, and how its messages
// are handled.
type mqttClientSpec struct {
	clientID string
	topic    string
	// ordered hands messages to handler one at a time, in the order they came. The handler must
	// then never block: while it runs, the client can't read anything else, acks included.
	ordered bool
	handler mqtt.MessageHandler
}

// SubscribeMQTT records locations with one MQTT client, and answers devices' requests with another.
// Requests have to be answered in the order each device sent them, and the first client handles
// each message in its own goroutine, so it can't keep that order.
func (env *Env) SubscribeMQTT(ctx context.Context) error {
	requests := newRequestQueue()
	go env.answerRequests(ctx, requests)

	clients := []mqttClientSpec{
		{
			clientID: env.configuration.MQTTClientID,
			topic:    env.configuration.MQTTTopic,
			ordered:  false,
			handler:  env.mqttMessageHandler,
		},
		{
			clientID: env.configuration.MQTTClientID + requestsClientIDSuffix,
			topic:    requestTopicFilter(env.configuration.MQTTTopic),
			ordered:  true,
			handler:  env.requestHandler(ctx, requests),
		},
	}

	errs := make(chan error, len(clients))
	for _, spec := range clients {
		go func() { errs <- env.runMQTTClient(ctx, spec) }()
	}

	var err error
	for range clients {
		err = errors.Join(err, <-errs)
	}

	return err
}

// requestTopicFilter is where devices' requests are, given the topic filter locations are read
// from: devices send them to their own topic followed by /request.
func requestTopicFilter(topic string) string {
	switch {
	case topic == "#":
		return "+/+" + requestTopicSuffix
	case strings.HasSuffix(topic, "/#"):
		return strings.TrimSuffix(topic, "#") + "+/+" + requestTopicSuffix
	default:
		return topic + requestTopicSuffix
	}
}

// runMQTTClient connects one client, and keeps it connected and subscribed until ctx is done.
func (env *Env) runMQTTClient(ctx context.Context, spec mqttClientSpec) error {
	log := slog.With("clientId", spec.clientID).With("topic", spec.topic)
	log.InfoContext(ctx, "Connecting to MQTT")

	mqtt.ERROR = slogMQTTAdapter{}

	var mqttClientOptions = mqtt.NewClientOptions()
	if env.configuration.MQTTURL != "" {
		mqttClientOptions.AddBroker(env.configuration.MQTTURL)
	} else {
		mqttClientOptions.AddBroker("tcp://localhost:1883")
	}

	if env.configuration.MQTTUsername != "" && env.configuration.MQTTPassword != "" {
		log.With("mqttUsername", env.configuration.MQTTUsername).
			InfoContext(ctx, "Authenticating to MQTT")
		mqttClientOptions.SetUsername(env.configuration.MQTTUsername)
		mqttClientOptions.SetPassword(env.configuration.MQTTPassword)
	} else {
		log.InfoContext(ctx, "Anon MQTT auth")
	}

	mqttClientOptions.CleanSession = false
	mqttClientOptions.ResumeSubs = true
	mqttClientOptions.ProtocolVersion = 4
	mqttClientOptions.SetAutoReconnect(true)
	// Without this, a broker that isn't up yet when the recorder starts is never tried again.
	mqttClientOptions.SetConnectRetry(true)
	mqttClientOptions.SetConnectRetryInterval(mqttRetryInterval)
	mqttClientOptions.SetOrderMatters(spec.ordered)
	mqttClientOptions.ClientID = spec.clientID
	mqttClientOptions.SetConnectionLostHandler(connectionLostHandler)
	mqttClientOptions.SetReconnectingHandler(reconnectingHandler)
	mqttClientOptions.AutoAckDisabled = true

	// Called in its own goroutine, on each connection.
	mqttClientOptions.SetOnConnectHandler(func(client mqtt.Client) {
		subscribeUntilDone(ctx, client, spec.topic, spec.handler)
	})

	mqttClient := mqtt.NewClient(mqttClientOptions)
	defer mqttClient.Disconnect(mqttDisconnectTimeoutMs)

	// With connect retry, this completes only once connected.
	mqttClientToken := mqttClient.Connect()
	select {
	case <-mqttClientToken.Done():
		if mqttClientToken.Error() != nil {
			log.With("err", mqttClientToken.Error()).ErrorContext(ctx, "Error connecting to mqtt")

			return mqttClientToken.Error()
		}
	case <-ctx.Done():
		return nil
	}

	log.InfoContext(ctx, "MQTT Connected")

	<-ctx.Done()

	log.InfoContext(ctx, "Closing MQTT")

	return nil
}

// subscribeUntilDone subscribes to topic, trying again while the broker refuses, for as long as
// this connection lasts: the next one subscribes for itself.
func subscribeUntilDone(
	ctx context.Context,
	client mqtt.Client,
	topic string,
	handler mqtt.MessageHandler,
) {
	for {
		err := subscribeToMQTT(ctx, client, topic, handler)
		if err == nil {
			return
		}

		slog.With("topic", topic).
			With("err", err).
			With("retryIn", mqttRetryInterval).
			ErrorContext(ctx, "Unable to subscribe to MQTT topic")

		select {
		case <-ctx.Done():
			return
		case <-time.After(mqttRetryInterval):
		}

		if !client.IsConnectionOpen() {
			return
		}
	}
}

func subscribeToMQTT(
	ctx context.Context,
	mqttClient mqtt.Client,
	topic string,
	handler mqtt.MessageHandler,
) error {
	qos := byte(1)
	slog.With("topic", topic).
		With("qos", qos).
		InfoContext(ctx, "MQTT Subscribing")

	mqttSubscribeToken := mqttClient.Subscribe(topic, qos, handler)
	if !mqttSubscribeToken.WaitTimeout(mqttRetryInterval) {
		return errSubscribeTimedOut
	}

	if mqttSubscribeToken.Error() != nil {
		return mqttSubscribeToken.Error()
	}

	// A broker that refuses a subscription, such as for its ACL, says so in the SUBACK, which
	// isn't an error to the client.
	if subscribeToken, ok := mqttSubscribeToken.(*mqtt.SubscribeToken); ok &&
		subscribeToken.Result()[topic] == subackFailure {
		return errSubscriptionRefused
	}

	slog.With("topic", topic).InfoContext(ctx, "MQTT Subscribed")

	return nil
}

var connectionLostHandler mqtt.ConnectionLostHandler = func(_ mqtt.Client, err error) {
	slog.With("err", err).
		ErrorContext(context.Background(), "MQTT Connection lost")
}

var reconnectingHandler mqtt.ReconnectHandler = func(_ mqtt.Client, _ *mqtt.ClientOptions) {
	slog.InfoContext(context.Background(), "MQTT Reconnecting")
}

func filterUsersContainsUser(filterUsers string, user string) bool {
	return slices.Contains(strings.Split(filterUsers, ","), user)
}

//nolint:funlen
func (env *Env) mqttMessageHandler(client mqtt.Client, msg mqtt.Message) {
	ctx := context.Background()
	slog.With("topic", msg.Topic()).
		With("qos", msg.Qos()).
		With("retained", msg.Retained()).
		InfoContext(ctx, "Received mqtt message")

	var locationMessage MQTTMsg

	err := json.Unmarshal(msg.Payload(), &locationMessage)
	if err != nil {
		slog.With("err", err).
			With("payload", msg.Payload()).
			ErrorContext(ctx, "Error decoding MQTT message")
		msg.Ack()

		return
	}

	if locationMessage.Type == requestType {
		// Answered by the requests client, which keeps them in order.
		msg.Ack()

		return
	}

	if locationMessage.Type != locationType {
		slog.With("msgType", locationMessage.Type).
			With("topic", msg.Topic()).
			InfoContext(ctx, "Skipping received message")
		msg.Ack()

		return
	}

	locationMessage.DeviceTimestamp = time.Unix(locationMessage.DeviceTimestampAsInt, 0)
	topicParts := strings.Split(msg.Topic(), "/")

	if len(topicParts) == 2 {
		locationMessage.User = topicParts[1]
	} else if len(topicParts) > 2 {
		locationMessage.Device = topicParts[len(topicParts)-1]
		locationMessage.User = topicParts[len(topicParts)-2]
	}

	if env.configuration.FilterUsers != "" &&
		!filterUsersContainsUser(env.configuration.FilterUsers, locationMessage.User) {
		slog.With("user", locationMessage.User).
			InfoContext(ctx, "Message from user not in filterUsers list. Skipping")
		msg.Ack()

		return
	}

	// Acquire semaphore slot then process in a goroutine so the MQTT library
	// can dispatch the next message immediately.
	env.insertSem <- struct{}{}

	go func() {
		defer func() { <-env.insertSem }()

		slog.With("timestamp", locationMessage.DeviceTimestamp.String()).
			With("messageId", locationMessage.MessageID).
			InfoContext(ctx, "Inserting into database")

		insertFunc := func() (any, error) {
			err2 := insertToDatabase(ctx,
				env.configuration.GeocodeOnInsert,
				env.configuration.EnablePrometheus,
				env.metrics,
				locationMessage,
				msg,
				env.database,
			)

			return nil, err2
		}

		_, err = backoff.Retry(ctx, insertFunc, backoff.WithMaxElapsedTime(1*time.Minute))
		if err != nil {
			slog.With("err", err).
				With("timestamp", locationMessage.DeviceTimestamp.String()).
				With("messageId", locationMessage.MessageID).
				With("payload", string(msg.Payload())).
				ErrorContext(ctx, "unable to insert location message to database after retries; panicking")
			panic(fmt.Sprintf("unrecoverable MQTT insert failure: %v", err))
		}

		env.tours.publish(locationMessage)
	}()
}

//nolint:funlen
func insertToDatabase(
	ctx context.Context,
	geoCodeOnInsert bool,
	enablePrometheus bool,
	metrics *Metrics,
	locationMessage MQTTMsg,
	msg mqtt.Message,
	database *sql.DB,
) error {
	ctx, cancelFn := context.WithTimeout(ctx, 5*time.Second)

	defer timeTrack(ctx, time.Now())
	defer cancelFn()

	dozeBoolean := bool(locationMessage.Doze)

	var lastInsertID int

	err := database.QueryRowContext(
		ctx,
		`insert into locations
(timestamp, devicetimestamp, accuracy, doze, batterylevel, connectiontype, point, altitude, verticalaccuracy, speed,
 "user", device, cog)
values ($1, $2, $3, $4, $5, $6, ST_SetSRID(ST_MakePoint($7, $8), 4326), $9, $10, $11, $12, $13, $14)
RETURNING id`,

		time.Now(),
		locationMessage.DeviceTimestamp,
		locationMessage.Accuracy,
		dozeBoolean,
		locationMessage.Battery,
		locationMessage.Connection,
		locationMessage.Longitude,
		locationMessage.Latitude,
		locationMessage.Altitude,
		locationMessage.VerticalAccuracy,
		locationMessage.Speed,
		locationMessage.User,
		locationMessage.Device,
		locationMessage.Course,
	).Scan(&lastInsertID)

	if ctx.Err() != nil { // We may have timed out
		slog.With("err", ctx.Err()).
			With("timestamp", locationMessage.DeviceTimestamp.String()).
			With("messageId", locationMessage.MessageID).
			ErrorContext(ctx, "Context error")

		return ctx.Err()
	}

	if err != nil { // Database error
		if dbErr, ok := errors.AsType[*pq.Error](err); ok {
			if dbErr.Code.Class().Name() == "integrity_constraint_violation" {
				// Duplicate point — skip it and move on.
				slog.With("err", dbErr).
					With("devicetimestamp", locationMessage.DeviceTimestamp.String()).
					With("lat", locationMessage.Latitude).
					With("lon", locationMessage.Longitude).
					WarnContext(ctx, "Could not insert location: integrity_constraint_violation")
				msg.Ack()

				return nil
			}

			slog.
				With("err", dbErr).
				With("errorCode", dbErr.Code).
				With("errorName", dbErr.Code.Name()).
				ErrorContext(ctx, "Unable to write location to database")

			return err
		}

		// Non-postgres error (network, driver, etc.) — return for retry.
		slog.With("err", err).
			ErrorContext(ctx, "Unexpected error inserting location")

		return err
	}

	msg.Ack()
	slog.With("id", lastInsertID).
		With("messageId", locationMessage.MessageID).
		DebugContext(ctx, "Inserted database location")

	if enablePrometheus {
		metrics.locationsReceived.Inc()
	}

	if geoCodeOnInsert {
		GeocodingWorkQueue <- lastInsertID
	}

	if DawarichForwardQueue != nil {
		select {
		case DawarichForwardQueue <- locationMessage:
		default:
			slog.With("id", lastInsertID).
				WarnContext(ctx, "Dawarich forward queue full, dropping location")
		}
	}

	return nil
}
