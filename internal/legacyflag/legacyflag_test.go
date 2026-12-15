package legacyflag

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNormalize(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"empty", nil, []string{}},
		{"long single-dash", []string{"serve", "-listen", "0.0.0.0:8080"}, []string{"serve", "--listen", "0.0.0.0:8080"}},
		{"mixed length", []string{"-dev", "-root", "/tmp"}, []string{"--dev", "--root", "/tmp"}},
		{"already double", []string{"--config=x"}, []string{"--config=x"}},
		{"true shorthands stay", []string{"-C", "/ws", "commit", "-m", "x"}, []string{"-C", "/ws", "commit", "-m", "x"}},
		{"negative number stays", []string{"log", "-n", "-3"}, []string{"log", "-n", "-3"}},
		{"bare dash is positional", []string{"cat", "-"}, []string{"cat", "-"}},
		{"terminator stops rewriting", []string{"cat", "--", "-weird"}, []string{"cat", "--", "-weird"}},
		{"uppercase not a long flag", []string{"-N"}, []string{"-N"}},
		{"equals form rewritten", []string{"-max-mb=512"}, []string{"--max-mb=512"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, Normalize(tc.in))
		})
	}
}
