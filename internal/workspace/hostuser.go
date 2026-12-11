package workspace

import "errors"

// HostEngineUserError refuses the host engine to a process running as root
// (euid 0): its commands run as this process's user with no isolation, so as
// root every agent command would own the machine. There is no opt-in (review
// G-N4, ruling R7(a)); the container engine refuses root the same way. The
// boot calls it too (it may not import the worker package) before it starts the local worker, which runs on this
// engine, so a refused child fails the boot instead of restarting forever.
func HostEngineUserError(euid int) error {
	if euid != 0 {
		return nil
	}
	return errors.New("the host engine would run every agent command as root, with no isolation; run as a user that is not root, " +
		"or run commands on a worker on the container engine (workspace.mode remote)")
}
