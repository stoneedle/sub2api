package main

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateSourceExportCannotReachStdout(t *testing.T) {
	for _, args := range [][]string{
		{"-export-source", "not-opened.env"},
		{"-data-action", "page-map", "-bundle-file", "not-opened.json"},
		{"-data-action", "announcement-map", "-bundle-file", "not-opened.json"},
		{"-data-action", "plan-announcements", "-bundle-file", "not-opened.json"},
		{"-data-action", "check-announcements", "-bundle-file", "not-opened.json"},
		{"-data-action", "import-announcements", "-bundle-file", "not-opened.json"},
		{"-data-action", "verify-announcements", "-bundle-file", "not-opened.json"},
		{"-data-action", "gift-map", "-bundle-file", "not-opened.json"},
		{"-data-action", "plan-gifts", "-bundle-file", "not-opened.json"},
		{"-data-action", "check-gifts", "-bundle-file", "not-opened.json"},
		{"-data-action", "import-gifts", "-bundle-file", "not-opened.json"},
		{"-data-action", "verify-gifts", "-bundle-file", "not-opened.json"},
		{"-data-action", "plan-media", "-bundle-file", "not-opened.json"},
		{"-data-action", "plan-obligations", "-bundle-file", "not-opened.json"},
		{"-export-media", "not-opened.json", "-source-env-file", "not-opened.env", "-media-dir", "not-created"},
		{"-verify-media-export", "not-opened.json", "-media-dir", "not-opened"},
	} {
		t.Run(args[0]+args[1], func(t *testing.T) {
			var out, errOut bytes.Buffer
			err := run(args, &out, &errOut)
			require.ErrorContains(t, err, "never stdout")
			assert.Empty(t, out.String())
		})
	}
}

func TestExistingReceiptIsRejectedBeforeDatabaseMutation(t *testing.T) {
	// Existing project file is the fixture; do not create a second DB, config,
	// or out-of-repository temporary directory for this CLI contract.
	before, err := os.ReadFile("main_test.go")
	require.NoError(t, err)
	var out, errOut bytes.Buffer
	err = run([]string{"-initialize-dev-target", "-out", "main_test.go"}, &out, &errOut)
	require.ErrorContains(t, err, "reserve report")
	after, err := os.ReadFile("main_test.go")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Empty(t, out.String())
}
