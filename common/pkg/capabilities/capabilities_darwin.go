package capabilities

import "github.com/moby/sys/capability"

// listSupported returns all known capabilities: on darwin containers run on
// the Linux kernel of a virtual machine, which is recent enough to support
// them all, and as a root user that has them all.
func listSupported() ([]capability.Cap, error) {
	return capability.ListKnown(), nil
}

var boundingSet = capStrList
