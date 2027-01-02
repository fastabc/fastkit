package file

import "testing"

// Both mutation and snapshot framing use length-prefixed detached object bytes.
func TestObjectPayloadFraming(t *testing.T) {
	header := []objectHeader{{}}
	for _, tc := range []struct {
		name    string
		raw     []byte
		headers []objectHeader
		ok      bool
	}{
		{"empty", nil, nil, true},
		{"empty-object", []byte{0, 0, 0, 0}, header, true},
		{"short-length", []byte{0, 0}, header, false},
		{"short-payload", []byte{0, 0, 0, 1}, header, false},
		{"trailing", []byte{0}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeObjectPayloads(tc.raw, tc.headers, "snapshot")
			if (err == nil) != tc.ok || (tc.ok && len(got) != len(tc.headers)) {
				t.Fatalf("decoded %d objects: %v", len(got), err)
			}
			if tc.ok && len(got) > 0 && got[0].Data != nil {
				t.Fatal("empty payload must remain nil")
			}
		})
	}
	raw := []byte{0, 0, 0, 1, 37}
	got, err := decodeObjectPayloads(raw, header, "mutation")
	if err != nil {
		t.Fatal(err)
	}
	raw[4]++
	if len(got) != 1 || len(got[0].Data) != 1 || got[0].Data[0] != 37 {
		t.Fatal("mutation data aliases frame")
	}
}
