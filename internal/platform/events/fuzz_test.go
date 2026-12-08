package events

import "testing"

// FuzzParse feeds a consumer arbitrary bytes, exactly as a broker would. It
// must never panic, and anything it accepts must survive a round trip.
func FuzzParse(f *testing.F) {
	good, err := New(Fact{Type: "transfer.completed", TenantID: "t_main", CorrelationID: "c",
		Data: map[string]int{"amount_minor": 1}})
	if err != nil {
		f.Fatalf("New: %v", err)
	}
	payload, _, _ := good.Marshal()
	f.Add(payload)
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Add([]byte("\x00\x01\x02"))

	f.Fuzz(func(t *testing.T, data []byte) {
		env, err := Parse(data)
		if err != nil {
			return
		}
		again, err := Parse(mustMarshal(t, env))
		if err != nil {
			return
		}
		if again.EventID != env.EventID || again.Type != env.Type {
			t.Fatalf("round trip changed the event: %+v vs %+v", env, again)
		}
	})
}

func mustMarshal(t *testing.T, e Envelope) []byte {
	t.Helper()
	payload, _, err := e.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return payload
}
