package packet

import "time"

var (
	DefaultReadTimeout  = time.Second * 30
	DefaultWriteTimeout = time.Second * 10
)
