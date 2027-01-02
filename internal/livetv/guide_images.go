package livetv

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// GuideImagesOwner stands for the program a guide row's stored image addresses
// were written for. A server that does not know their column writes another
// program over the row and leaves them: what they say they are for then differs
// from the row.
func GuideImagesOwner(icon, title, subtitle, description string, season, episode *int) string {
	number := func(n *int) int {
		if n == nil {
			return -1
		}
		return *n
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q %q %q %d %d", icon, title, subtitle, description, number(season), number(episode)))
	return hex.EncodeToString(sum[:8])
}
