package redis

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"

	osFixture "github.com/redhat-developer/gitops-operator/test/openshift/e2e/ginkgo/fixture/os"
)

// HAReplicationError returns nil when the Redis HA StatefulSet is replicating: exactly one
// of its pods is the master, with replicas-1 connected replicas, and every other pod is a
// replica whose link to the master is up. It reads INFO replication from each pod.
//
// Ready pods are not enough to know this. The Redis HA readiness probe only pings the
// local Redis, so a replica that cannot sync from its master stays Ready. That is how
// GITOPS-10178 looked: the upgrade to 1.21.0 dropped masterauth from redis.conf and every
// replica failed with NOAUTH while all three pods were Ready.
//
// Use it with Eventually, since replicas take a few seconds to sync after a (re)start:
//
//	Eventually(func() error { return redisFixture.HAReplicationError(ns, name+"-redis-ha-server", 3) }, "5m", "10s").Should(Succeed())
func HAReplicationError(namespace string, statefulSetName string, replicas int) error {
	// The password is read inside the pod, so it never appears in the test output. Newer
	// operators mount it at /app/config/redis-auth/auth; older ones set $AUTH.
	const script = `p="$(cat /app/config/redis-auth/auth 2>/dev/null)"; [ -n "$p" ] || p="${AUTH:-}"; ` +
		`REDISCLI_AUTH="$p" redis-cli info replication`

	masters, replicasUp := 0, 0
	var problems []string
	for i := 0; i < replicas; i++ {
		pod := fmt.Sprintf("%s-%d", statefulSetName, i)
		out, err := osFixture.ExecCommandWithOutputParam(false, true,
			"kubectl", "exec", "-n", namespace, "-c", "redis", "pod/"+pod, "--", "sh", "-c", script)
		if err != nil {
			return fmt.Errorf("%s: %w: %s", pod, err, out)
		}
		info := map[string]string{}
		for _, line := range strings.Split(out, "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
				info[k] = v
			}
		}
		switch info["role"] {
		case "master":
			masters++
			if want := strconv.Itoa(replicas - 1); info["connected_slaves"] != want {
				problems = append(problems, fmt.Sprintf("%s is the master with connected_slaves=%q, want %s", pod, info["connected_slaves"], want))
			}
		case "slave":
			if info["master_link_status"] == "up" {
				replicasUp++
			} else {
				problems = append(problems, fmt.Sprintf("%s is a replica with master_link_status=%q", pod, info["master_link_status"]))
			}
		default:
			problems = append(problems, fmt.Sprintf("%s has no replication role in its output: %q", pod, out))
		}
	}
	if masters != 1 {
		problems = append(problems, fmt.Sprintf("%d masters, want 1", masters))
	}
	if replicasUp != replicas-1 {
		problems = append(problems, fmt.Sprintf("%d replicas with the link up, want %d", replicasUp, replicas-1))
	}
	if len(problems) > 0 {
		GinkgoWriter.Println("redis HA replication:", strings.Join(problems, "; "))
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}
