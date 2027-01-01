package main

import (
	"context"
	"log/slog"
	"sync"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// pendingRequest is a device's request, waiting to be answered.
type pendingRequest struct {
	client  mqtt.Client
	topic   string
	payload []byte
}

// requestQueue holds devices' requests in the order they came, so each is answered after the ones
// before it: a device that asks to delete a tour and then for its tours mustn't be sent a list that
// still has it. It never blocks the MQTT client that fills it.
type requestQueue struct {
	mu      sync.Mutex
	pending []pendingRequest
	ready   chan struct{}
}

func newRequestQueue() *requestQueue {
	return &requestQueue{mu: sync.Mutex{}, pending: nil, ready: make(chan struct{}, 1)}
}

func (q *requestQueue) push(request pendingRequest) {
	q.mu.Lock()
	q.pending = append(q.pending, request)
	q.mu.Unlock()

	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *requestQueue) pop() (pendingRequest, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.pending) == 0 {
		return pendingRequest{client: nil, topic: "", payload: nil}, false
	}

	request := q.pending[0]
	q.pending = q.pending[1:]

	return request, true
}

// requestHandler queues each request that's from a user the recorder records.
func (env *Env) requestHandler(ctx context.Context, queue *requestQueue) mqtt.MessageHandler {
	return func(client mqtt.Client, msg mqtt.Message) {
		_, user, _, ok := deviceFromRequestTopic(msg.Topic())
		if ok && env.configuration.FilterUsers != "" &&
			!filterUsersContainsUser(env.configuration.FilterUsers, user) {
			slog.With("user", user).
				InfoContext(ctx, "Request from user not in filterUsers list. Skipping")
			msg.Ack()

			return
		}

		slog.With("topic", msg.Topic()).InfoContext(ctx, "Received request")
		queue.push(pendingRequest{client: client, topic: msg.Topic(), payload: msg.Payload()})
		msg.Ack()
	}
}

// answerRequests answers queued requests one at a time, until ctx is done.
func (env *Env) answerRequests(ctx context.Context, queue *requestQueue) {
	for {
		for {
			request, ok := queue.pop()
			if !ok {
				break
			}

			env.handleRequestMessage(ctx, request.client, request.topic, request.payload)
		}

		select {
		case <-ctx.Done():
			return
		case <-queue.ready:
		}
	}
}
