package config

import (
	"reflect"
	"testing"
)

func ip(v int) *int { return &v }

// `over` wins on the fields it sets and `base` is kept where `over` is nil: a
// fork that sets only temperature keeps the parent's top_p, and a per-run
// override wins field by field over the agent's. Neither input is aliased.
func TestMergeSampling_PerFieldOverlay(t *testing.T) {
	base := &Sampling{Temperature: new(0.2), TopP: new(0.9), Seed: ip(7)}
	over := &Sampling{Temperature: new(0.9)}
	got := MergeSampling(base, over)
	if want := (&Sampling{Temperature: new(0.9), TopP: new(0.9), Seed: ip(7)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("merged = %+v, want %+v", got, want)
	}
	*got.Temperature, *got.TopP = 1.5, 0.1
	if *over.Temperature != 0.9 || *base.TopP != 0.9 {
		t.Error("the merge aliases one of its inputs")
	}
	if MergeSampling(nil, nil) != nil || !reflect.DeepEqual(MergeSampling(base, nil), base) {
		t.Error("nil must merge as nothing set")
	}
	if got, over := MergeSampling(nil, &Sampling{TopP: new(0.5)}), (&Sampling{TopP: new(0.5)}); !reflect.DeepEqual(got, over) {
		t.Errorf("over nothing: %+v, want %+v", got, over)
	}
}

func TestSampling_CloneAndMergeCoverEveryField(t *testing.T) {
	full := allFieldsSet[Sampling](t, nil)
	coversEveryField(t, full, (*Sampling).Clone, MergeSampling, (*Sampling).IsZero)
}

// temperature 0.0 is deterministic, a real value and not unset.
func TestSampling_Temperature0IsMeaningful(t *testing.T) {
	if (&Sampling{Temperature: new(0.0)}).IsZero() {
		t.Error("Sampling{temperature: 0.0} reported IsZero")
	}
	if !(&Sampling{}).IsZero() || !(*Sampling)(nil).IsZero() {
		t.Error("an empty or nil Sampling should be IsZero")
	}
}

func TestSampling_Validate(t *testing.T) {
	for _, c := range []struct {
		in   *Sampling
		want string // "" = accepted
	}{
		{nil, ""},
		{&Sampling{Temperature: new(0.0)}, ""},
		{&Sampling{Temperature: new(2.0), TopP: new(1.0), TopK: ip(1)}, ""},
		{&Sampling{FrequencyPenalty: new(-2.0), PresencePenalty: new(2.0), Seed: ip(0)}, ""},
		{&Sampling{Temperature: new(2.1)}, "sampling.temperature 2.100 out of range [0,2]"},
		{&Sampling{Temperature: new(-0.1)}, "sampling.temperature -0.100 out of range"},
		{&Sampling{TopP: new(1.1)}, "sampling.top_p 1.100 out of range [0,1]"},
		{&Sampling{TopK: ip(0)}, "sampling.top_k 0 out of range"},
		{&Sampling{FrequencyPenalty: new(2.5)}, "sampling.frequency_penalty 2.500 out of range [-2,2]"},
		{&Sampling{PresencePenalty: new(-3.0)}, "sampling.presence_penalty -3.000 out of range [-2,2]"},
		{&Sampling{Stop: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}}, "sampling.stop has 9 sequences (max 8)"},
	} {
		checkRefusal(t, c.in.Validate(), c.want)
	}
}
