package login

import "testing"

func TestManagerPublishesAccountChangedEvents(t *testing.T) {
	m := newManager(Deps{})
	hub := m.Events()
	if hub == nil {
		t.Fatal("manager has no event hub")
	}
	ch, cancel := hub.Subscribe()
	defer cancel()
	first := syntheticSnapshot(t, "ws", map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "current": true, "status": "alive", "online": true})
	m.observeAccountStatus(first, "refresh")
	select {
	case event := <-ch:
		t.Fatalf("initial observation must not publish a change: %+v", event)
	default:
	}
	second := syntheticSnapshot(t, "ws",
		map[string]any{"id": "pcmgr:A", "provider": "pcmgr", "status": "alive", "online": true},
		map[string]any{"id": "pcmgr:B", "provider": "pcmgr", "current": true, "status": "alive", "online": true},
	)
	m.observeAccountStatus(second, "select")
	select {
	case event := <-ch:
		if event.Revision != publicSnapshotRevisionOf(second) || event.Reason != "select" || event.CurrentID != "pcmgr:B" {
			t.Fatalf("unexpected event: %+v", event)
		}
	default:
		t.Fatal("revision change did not publish an event")
	}
	m.observeAccountStatus(second, "refresh")
	select {
	case event := <-ch:
		t.Fatalf("unchanged revision republished: %+v", event)
	default:
	}
}
