package trace

import (
	"testing"
	"time"
)

func TestHubDropsFinishedRunAfterRetain(t *testing.T) {
	h := NewHub()
	h.Retain = 20 * time.Millisecond

	s := h.Stream("r1") // an agent takes the stream and publishes to it directly
	s.Publish(Event{Type: RunStarted, RunID: "r1"})
	if !h.Live("r1") {
		t.Fatal("a running run should be live")
	}
	s.Publish(Event{Type: RunEnded, RunID: "r1"})
	if !h.Live("r1") {
		t.Fatal("a just-finished run should stay live for replay")
	}

	deadline := time.Now().Add(time.Second)
	for h.Live("r1") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.Live("r1") || h.Len() != 0 {
		t.Fatalf("finished run still held after Retain (len %d)", h.Len())
	}
}

func TestHubForgetsViewerOnlyStreams(t *testing.T) {
	h := NewHub()
	_, cancel1 := h.Subscribe("elsewhere")
	_, cancel2 := h.Subscribe("elsewhere")
	cancel1()
	if !h.Live("elsewhere") {
		t.Fatal("stream dropped while a viewer is still watching")
	}
	cancel2()
	cancel2() // cancel is safe to call twice
	if h.Len() != 0 {
		t.Fatalf("a run nobody here is running should be dropped when its last viewer leaves (len %d)", h.Len())
	}
}

func TestHubKeepsOwnedStreamWhenViewersLeave(t *testing.T) {
	h := NewHub()
	s := h.Stream("mine")
	_, cancel := h.Subscribe("mine")
	cancel()
	if !h.Live("mine") {
		t.Fatal("the stream an agent is publishing to was dropped")
	}
	if h.Stream("mine") != s {
		t.Fatal("the agent's stream was replaced")
	}
}
