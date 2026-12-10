package internal

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWSReadLimit(t *testing.T) {
	assert.Equal(t, int64(-1), WSReadLimit(-1), "negative size means unlimited")
	assert.Equal(t, int64(-1), WSReadLimit(-100), "negative size means unlimited")
	assert.Equal(t, int64(0), WSReadLimit(0))
	assert.Equal(t, int64(1024), WSReadLimit(1024))
}
