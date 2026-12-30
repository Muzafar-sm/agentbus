package settings

import (
	"testing"
)

// "Use my config" does not offer two paths that hold sign-ins (his call,
// 2026-12-01): ~/.aws/credentials and ~/.config/gh/. This names those two
// only. ~/.aws/config stays offered; a person who keeps keys in it grants it
// knowingly.
func TestUsualHomeFilesLeaveOutAWSCredentialsAndGH(t *testing.T) {
	for _, f := range UsualHomeFiles {
		if f == "~/.aws/credentials" || f == "~/.config/gh/" {
			t.Errorf("%s is offered by Use my config", f)
		}
	}
}
