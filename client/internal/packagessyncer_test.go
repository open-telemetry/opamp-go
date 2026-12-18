package internal

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/internal"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewPackagesSyncer(t *testing.T) {
	tests := []struct {
		name          string
		clientFactory func(context.Context, *protobufs.DownloadableFile) (*http.Client, error)
		err           string
	}{
		{
			name:          "nil client factory",
			clientFactory: nil,
			err:           "httpClientFactory must not be nil",
		},
		{
			name: "non-nil client factory",
			clientFactory: func(context.Context, *protobufs.DownloadableFile) (*http.Client, error) {
				return &http.Client{}, nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := NewPackagesSyncer(
				nil,
				&protobufs.PackagesAvailable{},
				nil,
				&ClientSyncedState{},
				&InMemPackagesStore{},
				&sync.Mutex{},
				time.Second,
				tt.clientFactory,
			)
			if tt.err != "" {
				assert.EqualError(t, err, tt.err)
				assert.Nil(t, s)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, s)
			}
		})
	}
}

func TestPackageSyncerSync(t *testing.T) {
	tests := []struct {
		name                 string
		testFileContent      []byte
		getPackagesAvailable func(serverURL string, testFileContentHash []byte) *protobufs.PackagesAvailable
		expectedPackageState func(testFileContentHash []byte) types.PackageState
	}{
		{
			name:            "package available",
			testFileContent: []byte("test package content for testing"),
			getPackagesAvailable: func(serverURL string, testFileContentHash []byte) *protobufs.PackagesAvailable {
				return &protobufs.PackagesAvailable{
					Packages: map[string]*protobufs.PackageAvailable{
						"": {
							Type:    protobufs.PackageType_PackageType_TopLevel,
							Version: "1.0.0",
							Hash:    testFileContentHash[:],
							File: &protobufs.DownloadableFile{
								DownloadUrl: serverURL,
								ContentHash: testFileContentHash[:],
								Signature:   []byte{},
							},
						},
					},
					AllPackagesHash: testFileContentHash[:],
				}
			},
			expectedPackageState: func(testFileContentHash []byte) types.PackageState {
				return types.PackageState{
					Exists:  true,
					Type:    protobufs.PackageType_PackageType_TopLevel,
					Hash:    testFileContentHash[:],
					Version: "1.0.0",
				}
			},
		},
		{
			name:            "no packages available",
			testFileContent: []byte{},
			getPackagesAvailable: func(serverURL string, testFileContentHash []byte) *protobufs.PackagesAvailable {
				return &protobufs.PackagesAvailable{
					Packages: map[string]*protobufs.PackageAvailable{},
				}
			},
			expectedPackageState: func(_ []byte) types.PackageState {
				return types.PackageState{
					Exists:  true,
					Type:    protobufs.PackageType_PackageType_TopLevel,
					Hash:    []byte{},
					Version: "0.0.0",
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup test server
			_, serverURL := createTestHTTPServer(t, tt.testFileContent)

			// Setup packages available
			testFileContentHash := sha256.Sum256(tt.testFileContent)
			packagesAvailable := tt.getPackagesAvailable(serverURL, testFileContentHash[:])

			// Setup packages store with initial state
			store := NewInMemPackagesStore()
			store.SetAllPackagesHash([]byte{})
			store.SetPackageState("", types.PackageState{
				Exists:  true,
				Type:    protobufs.PackageType_PackageType_TopLevel,
				Hash:    []byte{},
				Version: "0.0.0",
			})

			// Setup packages syncer
			s, err := NewPackagesSyncer(
				&internal.NopLogger{},
				packagesAvailable,
				NewMockSender(),
				&ClientSyncedState{},
				store,
				&sync.Mutex{},
				time.Second,
				func(context.Context, *protobufs.DownloadableFile) (*http.Client, error) {
					return &http.Client{}, nil
				},
			)
			require.NoError(t, err)

			// Simulate Sync() so we can test the package installation without worrying about timing
			s.mux.Lock()
			err = s.initStatuses()
			require.NoError(t, err)
			err = s.clientSyncedState.SetPackageStatuses(s.statuses)
			require.NoError(t, err)

			// Run the sync operation
			s.doSync(context.Background())

			// Verify that the package state is as expected
			packageState, err := store.PackageState("")
			require.NoError(t, err)
			assert.Equal(t, tt.expectedPackageState(testFileContentHash[:]), packageState)
		})
	}
}

type packageStateErrorStore struct {
	*InMemPackagesStore
	lookupErr error
	saveErr   error
}

func (s *packageStateErrorStore) PackageState(name string) (types.PackageState, error) {
	if s.lookupErr != nil {
		return types.PackageState{}, s.lookupErr
	}
	return s.InMemPackagesStore.PackageState(name)
}

func (s *packageStateErrorStore) SetPackageState(name string, state types.PackageState) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	return s.InMemPackagesStore.SetPackageState(name, state)
}

func TestPackageSyncerReportsPackageStateError(t *testing.T) {
	const name = "my-addon"
	const content = "installed package content"
	contentHash := sha256.Sum256([]byte(content))
	offer := &protobufs.PackageAvailable{
		Type:    protobufs.PackageType_PackageType_Addon,
		Version: "2.0.0",
		Hash:    []byte("offered package hash"),
		File:    &protobufs.DownloadableFile{ContentHash: contentHash[:]},
	}
	lookupErr := errors.New("provider lookup failed")
	wantError := "cannot read state for package " + name + ": " + lookupErr.Error()
	for _, tc := range []struct {
		name       string
		oldVersion string
		oldHash    []byte
	}{
		{name: "fresh entry"},
		{name: "existing installed entry", oldVersion: "1.0.0", oldHash: []byte("old package hash")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &packageStateErrorStore{
				InMemPackagesStore: NewInMemPackagesStore(),
				lookupErr:          lookupErr,
			}
			local := types.PackageState{
				Exists:  true,
				Type:    offer.Type,
				Hash:    offer.Hash,
				Version: "2.0.0+local",
			}
			require.NoError(t, store.SetPackageState(name, local))
			require.NoError(t, store.UpdateContent(t.Context(), name, "", strings.NewReader(content), contentHash[:], nil))
			statuses := &protobufs.PackageStatuses{Packages: map[string]*protobufs.PackageStatus{}}
			if tc.oldVersion != "" {
				statuses.Packages[name] = &protobufs.PackageStatus{
					Name:                 name,
					Status:               protobufs.PackageStatusEnum_PackageStatusEnum_Installed,
					AgentHasVersion:      tc.oldVersion,
					AgentHasHash:         tc.oldHash,
					ServerOfferedVersion: tc.oldVersion,
					ServerOfferedHash:    tc.oldHash,
				}
			}
			s := &packagesSyncer{
				logger:            &internal.NopLogger{},
				localState:        store,
				clientSyncedState: &ClientSyncedState{},
				statuses:          statuses,
			}

			require.EqualError(t, s.syncPackage(t.Context(), name, offer), wantError)
			status := statuses.Packages[name]
			require.NotNil(t, status)
			assert.Equal(t, name, status.Name)
			assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed, status.Status)
			assert.Equal(t, wantError, status.ErrorMessage)
			assert.Equal(t, offer.Version, status.ServerOfferedVersion)
			assert.Equal(t, offer.Hash, status.ServerOfferedHash)
			assert.Equal(t, tc.oldVersion, status.AgentHasVersion)
			assert.Equal(t, tc.oldHash, status.AgentHasHash)

			store.lookupErr = nil
			require.NoError(t, s.syncPackage(t.Context(), name, offer))
			status = statuses.Packages[name]
			require.NotNil(t, status)
			assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_Installed, status.Status)
			assert.Empty(t, status.ErrorMessage)
			assert.Equal(t, offer.Version, status.AgentHasVersion)
			assert.Equal(t, local.Hash, status.AgentHasHash)
		})
	}
}

func TestPackageSyncerSavesInstalledPackageState(t *testing.T) {
	const name = "my-addon"
	content := []byte("test package content")
	server, url := createTestHTTPServer(t, content)
	contentHash := sha256.Sum256(content)
	offer := &protobufs.PackageAvailable{
		Type:    protobufs.PackageType_PackageType_Addon,
		Version: "2.0.0",
		Hash:    []byte("offered package hash"),
		File:    &protobufs.DownloadableFile{DownloadUrl: url, ContentHash: contentHash[:]},
	}
	want := types.PackageState{
		Exists:  true,
		Type:    offer.Type,
		Hash:    offer.Hash,
		Version: offer.Version,
	}
	for _, tc := range []struct {
		name            string
		replaceTopLevel bool
	}{
		{name: "first install"},
		{name: "type replacement", replaceTopLevel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewInMemPackagesStore()
			if tc.replaceTopLevel {
				require.NoError(t, store.SetPackageState(name, types.PackageState{
					Exists:  true,
					Type:    protobufs.PackageType_PackageType_TopLevel,
					Hash:    []byte("old package hash"),
					Version: "1.0.0",
				}))
			}
			s := &packagesSyncer{
				logger:            &internal.NopLogger{},
				localState:        store,
				clientSyncedState: &ClientSyncedState{},
				statuses:          &protobufs.PackageStatuses{Packages: map[string]*protobufs.PackageStatus{}},
				httpClientFactory: func(context.Context, *protobufs.DownloadableFile) (*http.Client, error) {
					return server.Client(), nil
				},
			}

			require.NoError(t, s.syncPackage(t.Context(), name, offer))
			got, err := store.PackageState(name)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestPackageSyncerReportsPackageStateSaveError(t *testing.T) {
	const name = "my-addon"
	const content = "test package content"
	contentHash := sha256.Sum256([]byte(content))
	oldAllHash := []byte("old aggregate hash")
	old := types.PackageState{
		Exists:  true,
		Type:    protobufs.PackageType_PackageType_Addon,
		Hash:    []byte("old package hash"),
		Version: "1.0.0",
	}
	offer := &protobufs.PackageAvailable{
		Type:    old.Type,
		Hash:    []byte("offered package hash"),
		Version: "2.0.0",
		File:    &protobufs.DownloadableFile{ContentHash: contentHash[:]},
	}
	available := &protobufs.PackagesAvailable{
		Packages:        map[string]*protobufs.PackageAvailable{name: offer},
		AllPackagesHash: []byte("offered aggregate hash"),
	}
	store := &packageStateErrorStore{InMemPackagesStore: NewInMemPackagesStore()}
	require.NoError(t, store.SetAllPackagesHash(oldAllHash))
	require.NoError(t, store.SetPackageState(name, old))
	require.NoError(t, store.UpdateContent(t.Context(), name, "", strings.NewReader(content), contentHash[:], nil))
	store.saveErr = errors.New("provider could not persist state")
	s, err := NewPackagesSyncer(&internal.NopLogger{}, available, nil, &ClientSyncedState{}, store, &sync.Mutex{}, time.Second,
		func(context.Context, *protobufs.DownloadableFile) (*http.Client, error) {
			t.Error("unexpected package download")
			return nil, errors.New("unexpected package download")
		})
	require.NoError(t, err)
	require.NoError(t, s.initStatuses())
	s.mux.Lock()
	s.doSync(t.Context())

	hash, err := store.AllPackagesHash()
	require.NoError(t, err)
	assert.Equal(t, oldAllHash, hash)
	report, err := store.LastReportedStatuses()
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.Equal(t, available.AllPackagesHash, report.ServerProvidedAllPackagesHash)
	status := report.Packages[name]
	require.NotNil(t, status)
	assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed, status.Status)
	assert.Equal(t, store.saveErr.Error(), status.ErrorMessage)
}

func TestPackageSyncerClearsPreviousErrorMessageAfterSuccessfulSync(t *testing.T) {
	content := []byte("test package content")
	_, serverURL := createTestHTTPServer(t, content)
	hash := sha256.Sum256(content)
	status := &protobufs.PackageStatus{
		Status:       protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed,
		ErrorMessage: "previous install failed",
	}
	file := &protobufs.DownloadableFile{DownloadUrl: serverURL, ContentHash: hash[:]}
	store := NewInMemPackagesStore()
	require.NoError(t, store.SetPackageState("", types.PackageState{
		Exists:  true,
		Type:    protobufs.PackageType_PackageType_TopLevel,
		Hash:    []byte("old package hash"),
		Version: "1.0.0",
	}))

	s := &packagesSyncer{
		logger:            &internal.NopLogger{},
		localState:        store,
		sender:            NewMockSender(),
		clientSyncedState: &ClientSyncedState{},
		statuses:          &protobufs.PackageStatuses{Packages: map[string]*protobufs.PackageStatus{"": status}},
		httpClientFactory: func(context.Context, *protobufs.DownloadableFile) (*http.Client, error) {
			return &http.Client{}, nil
		},
	}

	require.NoError(t, s.downloadFile(context.Background(), "", file))
	assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_Downloading, status.Status)
	assert.Empty(t, status.ErrorMessage)

	require.NoError(t, s.syncPackage(context.Background(), "", &protobufs.PackageAvailable{
		Type:    protobufs.PackageType_PackageType_TopLevel,
		Version: "1.0.1",
		Hash:    hash[:],
		File:    file,
	}))
	assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_Installed, status.Status)
	assert.Equal(t, "1.0.1", status.AgentHasVersion)
	assert.Empty(t, status.ErrorMessage)
}

type failingPackageDeletionStore struct {
	*InMemPackagesStore
	listErr     error
	deleteCalls int
}

func (s *failingPackageDeletionStore) Packages() ([]string, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.InMemPackagesStore.Packages()
}

func (s *failingPackageDeletionStore) DeletePackage(name string) error {
	s.deleteCalls++
	return fmt.Errorf("storage error for %s", name)
}

type packageSyncErrorLog struct {
	internal.NopLogger
	messages []string
}

func (l *packageSyncErrorLog) Errorf(_ context.Context, format string, args ...interface{}) {
	l.messages = append(l.messages, fmt.Sprintf(format, args...))
}

func TestPackageSyncerReportsEachUninstallFailure(t *testing.T) {
	const removedPackage = "already removed"
	oldHash := []byte("last successful offer")
	newHash := []byte("withdrawn packages")
	packages := []string{"package1", "package2"}
	for _, tc := range []struct {
		name          string
		listErr       error
		wantFailures  []string
		wantErrorLogs []string
	}{
		{
			name:         "each deletion fails",
			wantFailures: packages,
			wantErrorLogs: []string{
				"Cannot uninstall package package1: storage error for package1",
				"Cannot uninstall package package2: storage error for package2",
			},
		},
		{
			name:          "inventory lookup fails",
			listErr:       errors.New("inventory unavailable"),
			wantErrorLogs: []string{"Cannot list local packages: inventory unavailable"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &failingPackageDeletionStore{InMemPackagesStore: NewInMemPackagesStore(), listErr: tc.listErr}
			require.NoError(t, store.SetAllPackagesHash(oldHash))
			for _, name := range packages {
				require.NoError(t, store.CreatePackage(name, protobufs.PackageType_PackageType_TopLevel))
			}
			require.NoError(t, store.SetLastReportedStatuses(&protobufs.PackageStatuses{
				Packages: map[string]*protobufs.PackageStatus{
					removedPackage: {
						Name:   removedPackage,
						Status: protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed,
					},
				},
			}))

			logger := &packageSyncErrorLog{}
			s := &packagesSyncer{
				logger:            logger,
				available:         &protobufs.PackagesAvailable{AllPackagesHash: newHash},
				clientSyncedState: &ClientSyncedState{},
				localState:        store,
				sender:            NewMockSender(),
				mux:               &sync.Mutex{},
				doneCh:            make(chan struct{}),
			}
			require.NoError(t, s.Sync(t.Context()))
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("package sync did not complete")
			}

			reported := s.clientSyncedState.PackageStatuses()
			if tc.listErr == nil {
				assert.NotContains(t, reported.GetPackages(), removedPackage)
				require.Len(t, reported.GetPackages(), len(tc.wantFailures))
			} else {
				assert.Contains(t, reported.GetPackages(), removedPackage)
				require.Len(t, reported.GetPackages(), 1)
			}
			assert.Equal(t, len(tc.wantFailures), store.deleteCalls)
			assert.Equal(t, newHash, reported.GetServerProvidedAllPackagesHash())
			for _, name := range tc.wantFailures {
				status := reported.GetPackages()[name]
				assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed, status.GetStatus())
				assert.Equal(t, "storage error for "+name, status.GetErrorMessage())
			}
			assert.ElementsMatch(t, append(tc.wantErrorLogs, "Package syncing was not successful."), logger.messages)
			hash, err := store.AllPackagesHash()
			require.NoError(t, err)
			assert.Equal(t, oldHash, hash)
		})
	}
}

type reofferPackageStore struct {
	*InMemPackagesStore
	clientState *ClientSyncedState
	installing  *protobufs.PackageStatus
}

func (s *reofferPackageStore) FileContentHash(name string) ([]byte, error) {
	s.installing = s.clientState.PackageStatuses().GetPackages()[name]
	return s.InMemPackagesStore.FileContentHash(name)
}

func TestPackageSyncerReportsInstallingOnReofferAfterUninstall(t *testing.T) {
	const name = "package1"
	const content = "cached package content"
	contentHash := sha256.Sum256([]byte(content))
	offer := &protobufs.PackageAvailable{
		Type:    protobufs.PackageType_PackageType_TopLevel,
		Version: "2.0.0",
		Hash:    []byte("new package hash"),
		File:    &protobufs.DownloadableFile{ContentHash: contentHash[:]},
	}
	for _, status := range []protobufs.PackageStatusEnum{
		protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed,
		protobufs.PackageStatusEnum_PackageStatusEnum_Uninstalling,
	} {
		t.Run(status.String(), func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				local types.PackageState
			}{
				{name: "package still exists", local: types.PackageState{
					Exists: true, Type: offer.Type, Version: offer.Version, Hash: offer.Hash,
				}},
				{name: "package needs creation"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					store := &reofferPackageStore{InMemPackagesStore: NewInMemPackagesStore(), clientState: &ClientSyncedState{}}
					if tc.local.Exists {
						require.NoError(t, store.SetPackageState(name, tc.local))
					}
					require.NoError(t, store.UpdateContent(t.Context(), name, "", strings.NewReader(content), contentHash[:], nil))
					s := &packagesSyncer{
						logger:            &internal.NopLogger{},
						localState:        store,
						clientSyncedState: store.clientState,
						statuses: &protobufs.PackageStatuses{Packages: map[string]*protobufs.PackageStatus{
							name: {
								Name:            name,
								Status:          status,
								AgentHasVersion: "0.9.0",
								AgentHasHash:    []byte("previously reported hash"),
								ErrorMessage:    "delete failed",
							},
						}},
					}

					require.NoError(t, s.syncPackage(t.Context(), name, offer))
					progress := store.installing
					require.NotNil(t, progress)
					assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_Installing, progress.GetStatus())
					assert.Empty(t, progress.GetErrorMessage())
					assert.Equal(t, tc.local.Version, progress.GetAgentHasVersion())
					assert.Equal(t, tc.local.Hash, progress.GetAgentHasHash())
					assert.Equal(t, offer.Version, progress.GetServerOfferedVersion())
					assert.Equal(t, offer.Hash, progress.GetServerOfferedHash())
				})
			}
		})
	}
}

func TestPackageSyncerRetriesFailedReofferOfLastSuccessfulOffer(t *testing.T) {
	const name = "package1"
	content := []byte("reinstalled package content")
	contentHash := sha256.Sum256(content)
	server, url := createTestHTTPServer(t, content)
	state := types.PackageState{Exists: true, Version: "1.0.0", Hash: []byte("installed package hash")}
	offer := &protobufs.PackagesAvailable{
		AllPackagesHash: []byte("last successful offer"),
		Packages: map[string]*protobufs.PackageAvailable{
			name: {
				Version: state.Version,
				Hash:    state.Hash,
				File:    &protobufs.DownloadableFile{DownloadUrl: url, ContentHash: contentHash[:]},
			},
		},
	}
	store := &packageStateErrorStore{InMemPackagesStore: NewInMemPackagesStore()}
	require.NoError(t, store.SetPackageState(name, state))
	require.NoError(t, store.SetAllPackagesHash(offer.AllPackagesHash))
	require.NoError(t, store.SetLastReportedStatuses(&protobufs.PackageStatuses{
		Packages: map[string]*protobufs.PackageStatus{
			name: {Name: name, Status: protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed},
		},
	}))

	syncOffer := func() *protobufs.PackageStatus {
		s, err := NewPackagesSyncer(&internal.NopLogger{}, offer, nil, &ClientSyncedState{}, store, &sync.Mutex{}, time.Second,
			func(context.Context, *protobufs.DownloadableFile) (*http.Client, error) {
				return server.Client(), nil
			})
		require.NoError(t, err)
		require.NoError(t, s.Sync(t.Context()))
		<-s.Done()
		statuses, err := store.LastReportedStatuses()
		require.NoError(t, err)
		return statuses.GetPackages()[name]
	}

	store.lookupErr = errors.New("package state temporarily unavailable")
	status := syncOffer()
	require.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed, status.GetStatus())
	require.Contains(t, status.GetErrorMessage(), store.lookupErr.Error())

	store.lookupErr = nil
	status = syncOffer()
	assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_Installed, status.GetStatus())
	assert.Empty(t, status.GetErrorMessage())
	assert.Equal(t, content, store.GetContent()[name])
}

func TestPackageSyncerResumesInterruptedOperations(t *testing.T) {
	const name = "package1"
	content := []byte("restored package content")
	contentHash := sha256.Sum256(content)
	server, url := createTestHTTPServer(t, content)
	oldHash := []byte("last successful offer")
	local := types.PackageState{Exists: true, Version: "1.0.0", Hash: []byte("installed package hash")}
	for _, tc := range []struct {
		name    string
		reoffer bool
		status  protobufs.PackageStatusEnum
	}{
		{name: "still withdrawn", status: protobufs.PackageStatusEnum_PackageStatusEnum_Uninstalling},
		{name: "original offer restored", reoffer: true, status: protobufs.PackageStatusEnum_PackageStatusEnum_Uninstalling},
		{name: "interrupted reinstall while installing", reoffer: true, status: protobufs.PackageStatusEnum_PackageStatusEnum_Installing},
		{name: "interrupted reinstall while downloading", reoffer: true, status: protobufs.PackageStatusEnum_PackageStatusEnum_Downloading},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewInMemPackagesStore()
			require.NoError(t, store.SetPackageState(name, local))
			require.NoError(t, store.SetAllPackagesHash(oldHash))
			// Content is missing after an interrupted uninstall or reinstall, but metadata remains.
			require.NoError(t, store.SetLastReportedStatuses(&protobufs.PackageStatuses{
				Packages: map[string]*protobufs.PackageStatus{
					name: {
						Name: name, Status: tc.status,
						AgentHasVersion: local.Version, AgentHasHash: local.Hash,
					},
				},
			}))
			offer := &protobufs.PackagesAvailable{AllPackagesHash: []byte("withdrawn offer")}
			if tc.reoffer {
				offer.AllPackagesHash = oldHash
				offer.Packages = map[string]*protobufs.PackageAvailable{
					name: {
						Version: local.Version, Hash: local.Hash,
						File: &protobufs.DownloadableFile{DownloadUrl: url, ContentHash: contentHash[:]},
					},
				}
			}
			s, err := NewPackagesSyncer(&internal.NopLogger{}, offer, nil, &ClientSyncedState{}, store, &sync.Mutex{}, time.Second,
				func(context.Context, *protobufs.DownloadableFile) (*http.Client, error) {
					return server.Client(), nil
				})
			require.NoError(t, err)
			require.NoError(t, s.Sync(t.Context()))
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("package sync did not complete")
			}
			statuses, err := store.LastReportedStatuses()
			require.NoError(t, err)
			state, err := store.PackageState(name)
			require.NoError(t, err)
			assert.Equal(t, tc.reoffer, state.Exists)
			if tc.reoffer {
				status := statuses.GetPackages()[name]
				require.NotNil(t, status)
				assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_Installed, status.GetStatus())
				assert.Empty(t, status.GetErrorMessage())
				assert.Equal(t, local.Version, status.GetAgentHasVersion())
				assert.Equal(t, local.Hash, status.GetAgentHasHash())
				assert.Equal(t, content, store.GetContent()[name])
			} else {
				assert.Empty(t, statuses.GetPackages())
				packages, err := store.Packages()
				require.NoError(t, err)
				assert.Empty(t, packages)
			}
			hash, err := store.AllPackagesHash()
			require.NoError(t, err)
			assert.Equal(t, offer.AllPackagesHash, hash)
		})
	}
}

type missingPackageMetadataStore struct {
	*InMemPackagesStore
	lookupCalls int
	deleteErr   error
}

func (s *missingPackageMetadataStore) PackageState(string) (types.PackageState, error) {
	s.lookupCalls++
	return types.PackageState{}, errors.New("package metadata unavailable")
}

func (s *missingPackageMetadataStore) DeletePackage(name string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.InMemPackagesStore.DeletePackage(name)
}

func TestUninstallWithUnavailablePackageMetadata(t *testing.T) {
	const name = "package1"
	deleteErr := errors.New("delete failed")
	for _, tc := range []struct {
		name        string
		previous    *protobufs.PackageStatus
		deleteErr   error
		wantLookups int
	}{
		{
			name: "reuse saved metadata",
			previous: &protobufs.PackageStatus{
				Name: name, AgentHasVersion: "1.0", AgentHasHash: []byte("installed hash"),
				ServerOfferedVersion: "2.0", ServerOfferedHash: []byte("old offer hash"),
				ErrorMessage: "previous error", DownloadDetails: &protobufs.PackageDownloadDetails{DownloadPercent: 50},
			},
			deleteErr: deleteErr,
		},
		{name: "missing metadata and successful deletion", wantLookups: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &missingPackageMetadataStore{InMemPackagesStore: NewInMemPackagesStore(), deleteErr: tc.deleteErr}
			require.NoError(t, store.CreatePackage(name, protobufs.PackageType_PackageType_TopLevel))
			s := &packagesSyncer{
				logger:            &internal.NopLogger{},
				localState:        store,
				clientSyncedState: &ClientSyncedState{},
				statuses:          &protobufs.PackageStatuses{Packages: map[string]*protobufs.PackageStatus{name: tc.previous}},
			}
			wantVersion := tc.previous.GetAgentHasVersion()
			wantHash := tc.previous.GetAgentHasHash()

			err := s.uninstallPackage(t.Context(), name)
			assert.ErrorIs(t, err, tc.deleteErr)
			assert.Equal(t, tc.wantLookups, store.lookupCalls)
			progress := s.clientSyncedState.PackageStatuses().GetPackages()[name]
			assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_Uninstalling, progress.GetStatus())
			assert.Empty(t, progress.GetErrorMessage())
			assert.Empty(t, progress.GetServerOfferedVersion())
			assert.Empty(t, progress.GetServerOfferedHash())
			assert.Nil(t, progress.GetDownloadDetails())
			assert.Equal(t, wantVersion, progress.GetAgentHasVersion())
			assert.Equal(t, wantHash, progress.GetAgentHasHash())
			remaining, err := store.Packages()
			require.NoError(t, err)
			if tc.deleteErr == nil {
				assert.Empty(t, s.statuses.GetPackages())
				assert.Empty(t, remaining)
			} else {
				assert.Equal(t, []string{name}, remaining)
				status := s.statuses.GetPackages()[name]
				assert.Equal(t, protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed, status.GetStatus())
				assert.Equal(t, tc.deleteErr.Error(), status.GetErrorMessage())
			}
		})
	}
}

// createTestHTTPServer creates a test HTTP server that serves the given file content
// and returns the server and its URL. The server will be automatically closed
// when the test completes.
func createTestHTTPServer(t *testing.T, fileContent []byte) (*httptest.Server, string) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Write the file content
		w.WriteHeader(http.StatusOK)
		_, err := w.Write(fileContent)
		require.NoError(t, err)
	}))

	// Ensure the server is closed when the test completes
	t.Cleanup(func() {
		server.Close()
	})

	return server, server.URL
}
