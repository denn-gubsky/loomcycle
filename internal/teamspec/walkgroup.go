package teamspec

import (
	"errors"
	"fmt"
)

// WalkGroupNameMax bounds a walk group's name.
const WalkGroupNameMax = 128

// ValidateWalkGroupName says what is wrong with a walk group's name (RFC JR),
// in a team's walk_limit as in the group itself; nil for nothing.
func ValidateWalkGroupName(name string) error {
	if name == "" || len(name) > WalkGroupNameMax {
		return fmt.Errorf("a walk group's name has 1 to %d characters", WalkGroupNameMax)
	}
	for _, c := range []byte(name) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_', c == '.', c == '/', c == '-':
		default:
			return errors.New("a walk group's name holds only letters, digits and _ . / -")
		}
	}
	return nil
}
