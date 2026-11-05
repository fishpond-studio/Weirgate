package canon

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTextBlockAndUsageTotal(t *testing.T) {
	t.Parallel()

	blk := TextBlock("hello")
	assert.Equal(t, BlockText, blk.Type)
	assert.Equal(t, "hello", blk.Text)

	u := Usage{InputTokens: 12, OutputTokens: 8}
	assert.Equal(t, 20, u.TotalTokens())
}
