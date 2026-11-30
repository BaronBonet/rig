package subprocess

import (
	"os"
	"time"
)

// processGroupPollInterval is how often StopProcessGroup looks whether the
// group still has a process in it.
const processGroupPollInterval = 10 * time.Millisecond

// StopProcessGroup asks every process in the group that process leads to exit
// and returns once the group is empty. What is still in the group after grace
// is killed: a process that ignores the request, or one that was being started
// while the request was sent and so never got it.
func StopProcessGroup(process *os.Process, grace time.Duration) {
	_ = terminateProcessGroup(process)

	deadline := time.Now().Add(grace)
	// Once its leader has been waited for, the group keeps its ID only while
	// it has a member, and an empty group's ID can go to an unrelated one. So
	// the group is looked at often, to notice soon that it is empty, and is
	// killed only straight after it was seen to still have a member.
	for processGroupExists(process) {
		if !time.Now().Before(deadline) {
			_ = killProcessGroup(process)
			return
		}
		time.Sleep(processGroupPollInterval)
	}
}
