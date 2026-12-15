//go:build unix

package auditstream

import "syscall"

const oNoFollow = syscall.O_NOFOLLOW
