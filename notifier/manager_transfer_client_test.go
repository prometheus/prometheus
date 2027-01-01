package notifier

import (
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery/targetgroup"
)

// TestApplyConfigTransferredSendLoopClientRotation is a regression test for
// the secret-blind configHash transfer in Manager.ApplyConfig: rotating an
// inline Alertmanager credential produces the identical configHash, so the
// old set's send loops are transferred to the new set. The transferred loops
// must send with the new set's client, not the client built from the old
// credential.
func TestApplyConfigTransferredSendLoopClientRotation(t *testing.T) {
	load := func(password string) *config.Config {
		cfg := &config.Config{}
		s := `
alerting:
  alertmanagers:
  - static_configs:
    basic_auth:
      username: user
      password: ` + password + `
`
		require.NoError(t, yaml.UnmarshalStrict([]byte(s), cfg))
		require.Len(t, cfg.AlertingConfig.AlertmanagerConfigs, 1)
		return cfg
	}

	n := NewManager(&Options{}, model.UTF8Validation, nil)

	cfgA := load("secret-a")
	require.NoError(t, n.ApplyConfig(cfgA))

	// Discover one Alertmanager so the set owns a live send loop.
	tgs := make(map[string][]*targetgroup.Group)
	for k := range cfgA.AlertingConfig.AlertmanagerConfigs.ToMap() {
		tgs[k] = []*targetgroup.Group{{Targets: []model.LabelSet{{"__address__": "alertmanager:9093"}}}}
	}
	n.reload(tgs)

	require.Len(t, n.alertmanagers, 1)
	var oldSet *alertmanagerSet
	for _, s := range n.alertmanagers {
		oldSet = s
	}
	require.Len(t, oldSet.sendLoops, 1)
	var loop *sendLoop
	for _, l := range oldSet.sendLoops {
		loop = l
	}
	defer loop.stop()
	oldClient := loop.client
	require.Same(t, oldSet.client, oldClient)

	// Premise: the rotated config hashes identically (secrets are blind to
	// configHash), which is what makes ApplyConfig transfer the loops.
	cfgB := load("secret-b")
	probe, err := newAlertmanagerSet(cfgB.AlertingConfig.AlertmanagerConfigs.ToMap()[func() string {
		for k := range cfgB.AlertingConfig.AlertmanagerConfigs.ToMap() {
			return k
		}
		return ""
	}()], n.opts, n.logger, n.metrics)
	require.NoError(t, err)
	hashA, err := oldSet.configHash()
	require.NoError(t, err)
	hashB, err := probe.configHash()
	require.NoError(t, err)
	require.Equal(t, hashA, hashB)

	require.NoError(t, n.ApplyConfig(cfgB))

	require.Len(t, n.alertmanagers, 1)
	var newSet *alertmanagerSet
	for _, s := range n.alertmanagers {
		newSet = s
	}
	require.NotSame(t, oldSet.client, newSet.client)
	require.Len(t, newSet.sendLoops, 1)
	var transferred *sendLoop
	for _, l := range newSet.sendLoops {
		transferred = l
	}
	// The very same loop was transferred, and it now sends with the new
	// set's client.
	require.Same(t, loop, transferred)
	require.Same(t, newSet.client, transferred.client)
	require.NotSame(t, oldClient, transferred.client)
}
