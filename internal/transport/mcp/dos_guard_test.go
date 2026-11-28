package mcptransport

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCountAndCheckJSONElements_ExactBoundaries(t *testing.T) {
	counts := []struct {
		raw  string
		want int
	}{
		{`{"a":[1,2]}`, 4},
		{``, 0},
		{"  \n\t ", 0},
		{`null`, 1},
		{`{}`, 1},
		{`[]`, 1},
		{`"s"`, 1},
		{`{"a":{"b":{"c":true}},"d":"x","e":null}`, 6},
		{`[{"k":"v"},[],{}]`, 5},
	}
	for _, tc := range counts {
		got, err := CountAndCheckJSONElements(json.RawMessage(tc.raw), MaxToolInputElements, MaxToolInputDepth)
		if err != nil || got != tc.want {
			t.Fatalf("CountAndCheckJSONElements(%q) = (%d, %v), want (%d, nil)", tc.raw, got, err, tc.want)
		}
	}

	numbers := func(n int) string {
		return "[" + strings.TrimSuffix(strings.Repeat("7,", n), ",") + "]"
	}
	if got, err := CountAndCheckJSONElements(json.RawMessage(numbers(19_999)), MaxToolInputElements, MaxToolInputDepth); err != nil || got != 20_000 {
		t.Fatalf("19,999 numbers = (%d, %v), want (20000, nil)", got, err)
	}
	_, err := CountAndCheckJSONElements(json.RawMessage(numbers(20_000)), MaxToolInputElements, MaxToolInputDepth)
	var limitErr *InputLimitError
	if !errors.As(err, &limitErr) || *limitErr != (InputLimitError{Kind: "elements", Limit: 20_000}) {
		t.Fatalf("20,000 numbers err = %v, want *InputLimitError{elements, 20000}", err)
	}

	nested := func(depth int) string { return strings.Repeat("[", depth) + strings.Repeat("]", depth) }
	if _, err := CountAndCheckJSONElements(json.RawMessage(nested(64)), MaxToolInputElements, MaxToolInputDepth); err != nil {
		t.Fatalf("64 nested arrays err = %v, want nil", err)
	}
	_, err = CountAndCheckJSONElements(json.RawMessage(nested(65)), MaxToolInputElements, MaxToolInputDepth)
	if !errors.As(err, &limitErr) || *limitErr != (InputLimitError{Kind: "depth", Limit: 64}) {
		t.Fatalf("65 nested arrays err = %v, want *InputLimitError{depth, 64}", err)
	}
	// Objects count toward depth the same way arrays do.
	deepObj := strings.Repeat(`{"a":`, 65) + "1" + strings.Repeat("}", 65)
	if _, err := CountAndCheckJSONElements(json.RawMessage(deepObj), MaxToolInputElements, MaxToolInputDepth); !errors.As(err, &limitErr) || limitErr.Kind != "depth" {
		t.Fatalf("65 nested objects err = %v, want depth limit", err)
	}

	for _, raw := range []string{`{`, `{"a":1,}`, `[1 2]`, `{} {}`, `{"a"}`, `tru`, `]`} {
		if _, err := CountAndCheckJSONElements(json.RawMessage(raw), MaxToolInputElements, MaxToolInputDepth); !errors.Is(err, ErrMalformedJSON) {
			t.Fatalf("CountAndCheckJSONElements(%q) err = %v, want ErrMalformedJSON", raw, err)
		}
	}

	t.Run("5 MiB adversarial nesting terminates fast", func(t *testing.T) {
		adversarial := json.RawMessage(strings.Repeat("[", 5<<20))
		done := make(chan error, 1)
		go func() {
			_, err := CountAndCheckJSONElements(adversarial, MaxToolInputElements, MaxToolInputDepth)
			done <- err
		}()
		select {
		case err := <-done:
			var le *InputLimitError
			if !errors.As(err, &le) || le.Kind != "depth" {
				t.Fatalf("adversarial err = %v, want depth limit", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("adversarial input did not terminate within 2s")
		}
	})
	t.Run("5 MiB adversarial width terminates fast", func(t *testing.T) {
		adversarial := json.RawMessage("[" + strings.Repeat("0,", (5<<20)/2))
		done := make(chan error, 1)
		go func() {
			_, err := CountAndCheckJSONElements(adversarial, MaxToolInputElements, MaxToolInputDepth)
			done <- err
		}()
		select {
		case err := <-done:
			var le *InputLimitError
			if !errors.As(err, &le) || le.Kind != "elements" {
				t.Fatalf("adversarial err = %v, want elements limit", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("adversarial input did not terminate within 2s")
		}
	})
}
