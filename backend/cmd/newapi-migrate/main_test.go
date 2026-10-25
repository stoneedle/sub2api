package main

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateSourceExportCannotReachStdout(t *testing.T) {
	var out, errOut bytes.Buffer
	err := run([]string{"-export-source", "not-opened.env"}, &out, &errOut)
	require.ErrorContains(t, err, "never stdout")
	assert.Empty(t, out.String())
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
