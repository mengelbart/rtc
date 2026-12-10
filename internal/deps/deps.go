// Package deps pins the Pion libraries in go.mod until real packages import them.
package deps

import (
	_ "github.com/pion/dtls/v4"
	_ "github.com/pion/ice/v5"
	_ "github.com/pion/rtcp"
	_ "github.com/pion/rtp"
	_ "github.com/pion/sctp"
	_ "github.com/pion/sdp/v3"
	_ "github.com/pion/srtp/v3"
	_ "github.com/pion/stun/v5"
)
