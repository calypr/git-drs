package filter

import (
	"os"
	"strconv"
	"strings"

	gitconfig "github.com/calypr/git-drs/pkg/gitrepo/config"
)

func ShouldSkipSmudge() bool {
	if val := os.Getenv("GIT_LFS_SKIP_SMUDGE"); val != "" {
		return val == "1" || strings.ToLower(val) == "true"
	}
	if val := os.Getenv("GIT_DRS_SKIP_SMUDGE"); val != "" {
		return val == "1" || strings.ToLower(val) == "true"
	}
	if valStr, err := gitconfig.String("drs.skipsmudge"); err == nil && valStr != "" {
		if val, err := strconv.ParseBool(valStr); err == nil {
			return val
		}
	}
	if valStr, err := gitconfig.String("lfs.skipsmudge"); err == nil && valStr != "" {
		if val, err := strconv.ParseBool(valStr); err == nil {
			return val
		}
	}
	return true
}
