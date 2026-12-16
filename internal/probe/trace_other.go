//go:build !linux && !windows

package probe

import "errors"

// NewTracer：线路追踪只支持 Linux 和 Windows。
func NewTracer() (*Tracer, error) { return nil, errors.New("这个系统不支持线路追踪") }
