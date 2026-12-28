package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRun_WhenSubcommandMissingOrUnknown_ReturnsError(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "nil args", args: nil, wantErr: "missing subcommand"},
		{name: "empty args", args: []string{}, wantErr: "missing subcommand"},
		{name: "unknown", args: []string{"nope"}, wantErr: `unknown subcommand "nope"`},
		{name: "empty string", args: []string{""}, wantErr: `unknown subcommand ""`},
		{name: "first arg is reported", args: []string{"nope", "extra"}, wantErr: `unknown subcommand "nope"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.EqualError(t, run(tt.args), tt.wantErr)
		})
	}
}
