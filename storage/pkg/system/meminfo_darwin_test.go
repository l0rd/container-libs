package system

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadMemInfoDarwin(t *testing.T) {
	mi, err := ReadMemInfo()
	require.NoError(t, err)

	assert.Positive(t, mi.MemTotal)
	assert.GreaterOrEqual(t, mi.MemFree, int64(0))
	assert.LessOrEqual(t, mi.MemFree, mi.MemTotal)
	assert.Equal(t, int64(-1), mi.MemAvailable)
	assert.GreaterOrEqual(t, mi.SwapTotal, int64(0))
	assert.GreaterOrEqual(t, mi.SwapFree, int64(0))
	assert.LessOrEqual(t, mi.SwapFree, mi.SwapTotal)
}
