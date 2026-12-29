package add

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAddCmd(t *testing.T) {
	assert.Equal(t, "add", Cmd.Use)
	assert.NotEmpty(t, Cmd.Short)
}

func TestGen3Cmd(t *testing.T) {
	assert.Equal(t, "gen3 [remote-name] <organization/project>", Gen3Cmd.Use)
	assert.Empty(t, Gen3Cmd.Deprecated)
	assert.False(t, Gen3Cmd.Hidden)
}
