package login

func (m *manager) Events() *AccountEventHub {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.events == nil {
		m.events = NewAccountEventHub()
	}
	return m.events
}

func (m *manager) observeAccountStatus(out map[string]any, reason string) {
	if m == nil || out == nil {
		return
	}
	revision := publicSnapshotRevisionOf(out)
	m.mu.Lock()
	changed := m.lastRevision != 0 && revision != m.lastRevision
	m.lastRevision = revision
	if m.events == nil {
		m.events = NewAccountEventHub()
	}
	hub := m.events
	m.mu.Unlock()
	if changed {
		hub.Publish(out, reason)
	}
}
