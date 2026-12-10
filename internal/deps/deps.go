// Package deps pins libraries in go.mod until real packages import them.
package deps

import (
	_ "github.com/mengelbart/cca"
	_ "github.com/pion/sctp"
	_ "github.com/pion/stun/v5"
)
