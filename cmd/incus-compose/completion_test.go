package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus-compose/internal/testlib"
)

// TestShellCompletion drives the request the scripts urfave/cli generates send:
// the marker is the last argument, and stdout is all the shell is given.
func TestShellCompletion(t *testing.T) {
	compose := testlib.Fixture(t, "wordpress", "compose.yaml")

	tests := []struct {
		name string
		env  []string
		args []string
		want []string
		// includes is asserted instead of want when the output is the flag
		// suggestions of urfave/cli, which are not ours to pin down.
		includes string
	}{
		{
			name: "every service of the project is offered",
			args: []string{"-f", compose, "start", shellCompletionFlag},
			want: []string{"db", "wordpress"},
		},
		{
			name: "an unreachable remote is no reason to offer nothing",
			env:  []string{"INCUS_REMOTE=no-such-remote"},
			args: []string{"-f", compose, "start", shellCompletionFlag},
			want: []string{"db", "wordpress"},
		},
		{
			name: "the service already on the command line is left out",
			args: []string{"-f", compose, "stop", "db", shellCompletionFlag},
			want: []string{"wordpress"},
		},
		{
			name: "exec offers services for its first word",
			args: []string{"-f", compose, "exec", shellCompletionFlag},
			want: []string{"db", "wordpress"},
		},
		{
			name: "exec leaves the word after the service alone",
			args: []string{"-f", compose, "exec", "db", shellCompletionFlag},
			want: []string{},
		},
		{
			name: "run offers services for its first word",
			args: []string{"-f", compose, "run", shellCompletionFlag},
			want: []string{"db", "wordpress"},
		},
		{
			name: "port offers services for its first word",
			args: []string{"-f", compose, "port", shellCompletionFlag},
			want: []string{"db", "wordpress"},
		},
		{
			name: "port-forward offers services for its first word",
			args: []string{"-f", compose, "port-forward", shellCompletionFlag},
			want: []string{"db", "wordpress"},
		},
		{
			name: "backup restore leaves the timestamp word alone",
			args: []string{"-f", compose, "backup", "restore", shellCompletionFlag},
			want: []string{},
		},
		{
			name: "backup restore offers services after the timestamp",
			args: []string{"-f", compose, "backup", "restore", "20260101000000", "db", shellCompletionFlag},
			want: []string{"wordpress"},
		},
		{
			name: "cp prefixes its first path word with the service",
			args: []string{"-f", compose, "cp", shellCompletionFlag},
			want: []string{"db:", "wordpress:"},
		},
		{
			name: "cp prefixes its second path word with the service",
			args: []string{"-f", compose, "cp", "/srv", shellCompletionFlag},
			want: []string{"db:", "wordpress:"},
		},
		{
			name: "cp leaves the second path alone once the first has the service",
			args: []string{"-f", compose, "cp", "db:/srv", shellCompletionFlag},
			want: []string{},
		},
		{
			name: "cp leaves words past its two paths alone",
			args: []string{"-f", compose, "cp", "db:/srv", "out", shellCompletionFlag},
			want: []string{},
		},
		{
			name:     "a word in front of a dash asks for flags, not services",
			args:     []string{"start", "-", shellCompletionFlag},
			includes: "--with-deps",
		},
		{
			name:     "the completion script itself needs no server",
			env:      []string{"INCUS_REMOTE=no-such-remote"},
			args:     []string{"completion", "zsh"},
			includes: "#compdef incus-compose",
		},
		{
			name: "a project that does not load offers nothing",
			args: []string{"--project-directory", t.TempDir(), "start", shellCompletionFlag},
			want: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, err := testlib.RunCompose(t.Context(), t, t.Name(), "", tt.env, tt.args...)
			require.NoError(t, err)

			if tt.includes != "" {
				assert.Contains(t, stdout, tt.includes)
				return
			}

			assert.Equal(t, tt.want, strings.Fields(stdout))
		})
	}
}
