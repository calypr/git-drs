package filter

import (
	"os"
	"strconv"
	"strings"

	"github.com/calypr/git-drs/pkg/git"
)

func ShouldSkipSmudge() bool {
	if val := os.Getenv("GIT_LFS_SKIP_SMUDGE"); val != "" {
		return val == "1" || strings.ToLower(val) == "true"
	}
	if val := os.Getenv("GIT_DRS_SKIP_SMUDGE"); val != "" {
		return val == "1" || strings.ToLower(val) == "true"
	}
	if valStr, err := git.ConfigString("drs.skipsmudge"); err == nil && valStr != "" {
		if val, err := strconv.ParseBool(valStr); err == nil {
			return val
		}
	}
	if valStr, err := git.ConfigString("lfs.skipsmudge"); err == nil && valStr != "" {
		if val, err := strconv.ParseBool(valStr); err == nil {
			return val
		}
	}
	return true
}
