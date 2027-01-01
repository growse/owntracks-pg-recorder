package main

import (
	"strconv"
	"testing"
)

func TestRequestTopicFilter(t *testing.T) {
	t.Parallel()

	for topic, want := range map[string]string{
		"owntracks/#":   "owntracks/+/+/request",
		"#":             "+/+/request",
		"owntracks/+/+": "owntracks/+/+/request",
	} {
		if got := requestTopicFilter(topic); got != want {
			t.Errorf("requestTopicFilter(%q) = %q, want %q", topic, got, want)
		}
	}
}

func TestRequestsAreTakenInTheOrderTheyCame(t *testing.T) {
	t.Parallel()

	queue := newRequestQueue()
	for i := range 100 {
		queue.push(pendingRequest{client: nil, topic: strconv.Itoa(i), payload: nil})
	}

	for i := range 100 {
		request, ok := queue.pop()
		if !ok || request.topic != strconv.Itoa(i) {
			t.Fatalf("request %d: got %q, %v", i, request.topic, ok)
		}
	}

	if _, ok := queue.pop(); ok {
		t.Error("an empty queue gave a request")
	}
}
