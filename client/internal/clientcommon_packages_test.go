package internal

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/protobufs"
)

func TestSetPackageStatusesBeforeFirstOffer(t *testing.T) {
	sender := NewMockSender()
	c := NewClientCommon(nil, sender)
	caps := protobufs.AgentCapabilities_AgentCapabilities_ReportsPackageStatuses
	require.NoError(t, c.ClientSyncedState.SetCapabilities(&caps))
	require.NoError(t, c.ClientSyncedState.SetPackageStatuses(&protobufs.PackageStatuses{}))
	require.ErrorIs(t, c.SetPackageStatuses(nil), errPackageStatusesMissing)

	statuses := &protobufs.PackageStatuses{Packages: map[string]*protobufs.PackageStatus{
		"local": {Name: "local", AgentHasVersion: "1.0", AgentHasHash: []byte{1}},
	}}
	require.NoError(t, c.SetPackageStatuses(statuses))
	require.True(t, proto.Equal(statuses, sender.NextMessage().PopPending().GetPackageStatuses()))

	statuses.ServerProvidedAllPackagesHash = []byte{2}
	require.NoError(t, c.SetPackageStatuses(statuses))
	statuses.ServerProvidedAllPackagesHash = nil
	require.ErrorIs(t, c.SetPackageStatuses(statuses), errServerProvidedAllPackagesHashNil)
	require.Equal(t, []byte{2}, c.ClientSyncedState.PackageStatuses().GetServerProvidedAllPackagesHash())
}
