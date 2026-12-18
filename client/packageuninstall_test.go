package client

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opamp-go/client/internal"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
)

type uninstallTestStore struct {
	*internal.InMemPackagesStore
	beforeDelete func(string) error
}

func (s *uninstallTestStore) DeletePackage(name string) error {
	if err := s.beforeDelete(name); err != nil {
		return err
	}
	return s.InMemPackagesStore.DeletePackage(name)
}

func TestPackageUninstallStatuses(t *testing.T) {
	installed := &protobufs.PackagesAvailable{
		AllPackagesHash: []byte("installed offer"),
		Packages: map[string]*protobufs.PackageAvailable{
			"package1": {
				Type:    protobufs.PackageType_PackageType_TopLevel,
				Version: "1.0.0",
				Hash:    []byte("installed package hash"),
				File: &protobufs.DownloadableFile{
					DownloadUrl: "http://127.0.0.1/unused",
					ContentHash: []byte("package file hash"),
				},
			},
		},
	}
	withdrawn := &protobufs.PackagesAvailable{AllPackagesHash: []byte("withdrawn offer")}

	for _, tc := range []struct {
		name  string
		offer *protobufs.PackagesAvailable
	}{
		{name: "retry uninstall", offer: withdrawn},
		{name: "restore installed status on re-offer of last synced hash", offer: installed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testClients(t, func(t *testing.T, client OpAMPClient) {
				srv := internal.StartMockServer(t)
				srv.EnableExpectMode()
				allowDelete := make(chan struct{})
				releaseDelete := sync.OnceFunc(func() { close(allowDelete) })
				defer func() {
					releaseDelete()
					srv.Close()
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					assert.NoError(t, client.Stop(ctx))
				}()

				failFirst := true
				deleteErr := errors.New("permission denied")
				store := &uninstallTestStore{
					InMemPackagesStore: internal.NewInMemPackagesStore(),
					beforeDelete: func(name string) error {
						if name == "package1" && failFirst {
							failFirst = false
							<-allowDelete
							return deleteErr
						}
						return nil
					},
				}
				original := installed.Packages["package1"]
				require.NoError(t, store.SetPackageState("package1", types.PackageState{
					Exists: true, Type: original.Type, Hash: original.Hash, Version: original.Version,
				}))
				require.NoError(t, store.UpdateContent(t.Context(), "package1", "", strings.NewReader("installed content"), original.File.ContentHash, nil))
				require.NoError(t, store.CreatePackage("package2", original.Type))
				require.NoError(t, store.SetAllPackagesHash(installed.AllPackagesHash))

				syncs := make(chan (<-chan struct{}), 2)
				settings := types.StartSettings{
					OpAMPServerURL: "ws://" + srv.Endpoint,
					Capabilities: protobufs.AgentCapabilities_AgentCapabilities_AcceptsPackages |
						protobufs.AgentCapabilities_AgentCapabilities_ReportsPackageStatuses,
					PackagesStateProvider: store,
					Callbacks: types.Callbacks{
						DownloadHTTPClient: func(context.Context, *protobufs.DownloadableFile) (*http.Client, error) {
							t.Error("unexpected package download")
							return nil, errors.New("unexpected package download")
						},
						OnMessage: func(ctx context.Context, msg *types.MessageData) {
							if msg.PackageSyncer != nil && assert.NoError(t, msg.PackageSyncer.Sync(ctx)) {
								syncs <- msg.PackageSyncer.Done()
							}
						},
					},
				}
				prepareClient(t, &settings, client)
				require.NoError(t, client.Start(t.Context(), settings))
				srv.Expect(func(msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
					return &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid, PackagesAvailable: withdrawn}
				})

				assertUninstallStatus := func(msg *protobufs.AgentToServer, want protobufs.PackageStatusEnum) bool {
					status := msg.GetPackageStatuses().GetPackages()["package1"]
					if status.GetStatus() != want {
						return false
					}
					assert.Equal(t, "package1", status.GetName())
					assert.Equal(t, original.Version, status.GetAgentHasVersion())
					assert.Equal(t, original.Hash, status.GetAgentHasHash())
					assert.Empty(t, status.GetServerOfferedVersion())
					assert.Empty(t, status.GetServerOfferedHash())
					assert.Nil(t, status.GetDownloadDetails())
					assert.Equal(t, withdrawn.AllPackagesHash, msg.GetPackageStatuses().GetServerProvidedAllPackagesHash())
					return true
				}
				srv.EventuallyExpect("uninstall in progress", func(msg *protobufs.AgentToServer) (*protobufs.ServerToAgent, bool) {
					match := assertUninstallStatus(msg, protobufs.PackageStatusEnum_PackageStatusEnum_Uninstalling)
					if match {
						assert.Empty(t, msg.GetPackageStatuses().GetPackages()["package1"].GetErrorMessage())
						releaseDelete()
					}
					return &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}, match
				})
				srv.EventuallyExpect("final uninstall failure", func(msg *protobufs.AgentToServer) (*protobufs.ServerToAgent, bool) {
					response := &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}
					if !assertUninstallStatus(msg, protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed) ||
						len(msg.GetPackageStatuses().GetPackages()) != 1 {
						return response, false
					}
					assert.Equal(t, deleteErr.Error(), msg.GetPackageStatuses().GetPackages()["package1"].GetErrorMessage())
					response.Flags = uint64(protobufs.ServerToAgentFlags_ServerToAgentFlags_ReportFullState)
					return response, true
				})
				waitForPackageSync(t, syncs)
				hash, err := store.AllPackagesHash()
				require.NoError(t, err)
				assert.Equal(t, installed.AllPackagesHash, hash)
				persisted, err := store.LastReportedStatuses()
				require.NoError(t, err)
				assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed, persisted.GetPackages()["package1"].GetStatus())
				remaining, err := store.Packages()
				require.NoError(t, err)
				assert.Equal(t, []string{"package1"}, remaining)
				srv.EventuallyExpect("uninstall failure in full state", func(msg *protobufs.AgentToServer) (*protobufs.ServerToAgent, bool) {
					match := msg.GetAgentDescription() != nil && assertUninstallStatus(msg, protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed)
					response := &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}
					if match {
						response.PackagesAvailable = tc.offer
					}
					return response, match
				})

				srv.EventuallyExpect("final package state", func(msg *protobufs.AgentToServer) (*protobufs.ServerToAgent, bool) {
					response := &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid}
					statuses := msg.GetPackageStatuses()
					if statuses == nil {
						return response, false
					}
					offer := tc.offer.Packages["package1"]
					if offer == nil {
						return response, len(statuses.GetPackages()) == 0
					}
					status := statuses.GetPackages()["package1"]
					if status == nil || status.GetStatus() != protobufs.PackageStatusEnum_PackageStatusEnum_Installed {
						return response, false
					}
					assert.Equal(t, offer.Version, status.GetAgentHasVersion())
					assert.Equal(t, offer.Hash, status.GetAgentHasHash())
					assert.Equal(t, offer.Version, status.GetServerOfferedVersion())
					assert.Equal(t, offer.Hash, status.GetServerOfferedHash())
					assert.Empty(t, status.GetErrorMessage())
					return response, true
				})
				waitForPackageSync(t, syncs)
				hash, err = store.AllPackagesHash()
				require.NoError(t, err)
				assert.Equal(t, tc.offer.AllPackagesHash, hash)
				local, err := store.PackageState("package1")
				require.NoError(t, err)
				assert.Equal(t, tc.offer.Packages["package1"] != nil, local.Exists)
			})
		})
	}
}

func waitForPackageSync(t *testing.T, syncs <-chan (<-chan struct{})) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case done := <-syncs:
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("package sync did not complete")
		}
	case <-ctx.Done():
		t.Fatal("package sync did not start")
	}
}
