package store

import (
	"testing"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestBuildWatchEvent_AddAndUpdate(t *testing.T) {
	tests := []struct {
		name     string
		event    *clientv3.Event
		wantType WatchEventType
	}{
		{
			name: "new flow",
			event: &clientv3.Event{
				Type: clientv3.EventTypePut,
				Kv: &mvccpb.KeyValue{
					Key:            []byte("/flowpipe/flows/example/active"),
					CreateRevision: 1,
					ModRevision:    1,
				},
			},
			wantType: WatchAdded,
		},
		{
			name: "updated flow",
			event: &clientv3.Event{
				Type: clientv3.EventTypePut,
				Kv: &mvccpb.KeyValue{
					Key:            []byte("/flowpipe/flows/example/active"),
					CreateRevision: 1,
					ModRevision:    2,
				},
			},
			wantType: WatchUpdated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev, ok := buildWatchEvent(tt.event)
			if !ok {
				t.Fatalf("expected event to be processed")
			}
			if ev.Type != tt.wantType {
				t.Fatalf("event type = %s, want %s", ev.Type, tt.wantType)
			}
			// Events carry only the name; the controller reads the store.
			if ev.Flow == nil || ev.Flow.Name != "example" || ev.Flow.Spec != nil {
				t.Fatalf("unexpected flow payload %#v", ev.Flow)
			}
		})
	}
}

func TestBuildWatchEvent_Delete(t *testing.T) {
	event := &clientv3.Event{
		Type: clientv3.EventTypeDelete,
		Kv: &mvccpb.KeyValue{
			Key: []byte("/flowpipe/flows/example/active"),
		},
	}

	ev, ok := buildWatchEvent(event)
	if !ok {
		t.Fatalf("expected delete event to be processed")
	}
	if ev.Type != WatchDeleted {
		t.Fatalf("event type = %s, want %s", ev.Type, WatchDeleted)
	}
	if ev.Flow == nil || ev.Flow.Name != "example" || ev.Flow.Spec != nil {
		t.Fatalf("unexpected flow payload %#v", ev.Flow)
	}
}

func TestBuildWatchEvent_IgnoresOtherKeys(t *testing.T) {
	for _, key := range []string{
		"/flowpipe/flows/example/status",
		"/flowpipe/flows/example/versions/1/spec",
		"/flowpipe/flows//active",
		"/flowpipe/flows/a/b/active",
		"/other/example/active",
	} {
		event := &clientv3.Event{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{Key: []byte(key)}}
		if _, ok := buildWatchEvent(event); ok {
			t.Fatalf("%s: expected event to be ignored", key)
		}
	}
	if _, ok := buildWatchEvent(nil); ok {
		t.Fatal("nil event must be ignored")
	}
	if _, ok := buildWatchEvent(&clientv3.Event{}); ok {
		t.Fatal("event without kv must be ignored")
	}
	bad := &clientv3.Event{Type: 99, Kv: &mvccpb.KeyValue{Key: []byte("/flowpipe/flows/x/active")}}
	if _, ok := buildWatchEvent(bad); ok {
		t.Fatal("unknown event type must be ignored")
	}
}
