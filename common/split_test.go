package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSplitCSV(t *testing.T) {
	assert.Nil(t, SplitCSV(""))
	assert.Nil(t, SplitCSV(" , ,"))
	assert.Equal(t, []string{"a"}, SplitCSV("a"))
	assert.Equal(t, []string{"a", "b"}, SplitCSV(" a ,, b ,"))
}
