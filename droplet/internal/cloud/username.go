package cloud

import "strings"

func isGeneratedUsername(name string) bool {
	if name == "player" || name == "scratchattach" {
		return true
	}
	if len(name) < 7 || len(name) > 15 || !strings.EqualFold(name[:6], "player") {
		return false
	}
	for i := 6; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}
