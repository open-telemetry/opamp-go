package internal

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
)

// packagesSyncer performs the package syncing process.
type packagesSyncer struct {
	logger            types.Logger
	available         *protobufs.PackagesAvailable
	clientSyncedState *ClientSyncedState
	localState        types.PackagesStateProvider
	sender            Sender
	reporterInterval  time.Duration

	httpClientFactory func(context.Context, *protobufs.DownloadableFile) (*http.Client, error)
	statuses          *protobufs.PackageStatuses
	mux               *sync.Mutex
	doneCh            chan struct{}
}

// NewPackagesSyncer creates a new packages syncer.
func NewPackagesSyncer(
	logger types.Logger,
	available *protobufs.PackagesAvailable,
	sender Sender,
	clientSyncedState *ClientSyncedState,
	packagesStateProvider types.PackagesStateProvider,
	mux *sync.Mutex,
	reporterInterval time.Duration,
	httpClientFactory func(context.Context, *protobufs.DownloadableFile) (*http.Client, error),
) (*packagesSyncer, error) {
	if httpClientFactory == nil {
		return nil, fmt.Errorf("httpClientFactory must not be nil")
	}
	return &packagesSyncer{
		logger:            logger,
		available:         available,
		sender:            sender,
		clientSyncedState: clientSyncedState,
		localState:        packagesStateProvider,
		doneCh:            make(chan struct{}),
		mux:               mux,
		reporterInterval:  reporterInterval,
		httpClientFactory: httpClientFactory,
	}, nil
}

// Sync performs the package syncing process.
func (s *packagesSyncer) Sync(ctx context.Context) error {
	// Prepare package statuses.
	// Grab a lock to make sure that package statuses are not overridden by
	// another call to Sync running in parallel.
	// In case Sync returns early with an error, take care of unlocking the
	// mutex in this goroutine; otherwise it will be unlocked at the end
	// of the sync operation.
	s.mux.Lock()
	if err := s.initStatuses(); err != nil {
		s.mux.Unlock()
		return err
	}

	if err := s.clientSyncedState.SetPackageStatuses(s.statuses); err != nil {
		s.mux.Unlock()
		return err
	}

	// Now do the actual syncing in the background and release the lock from
	// inside of the goroutine.
	go s.doSync(ctx)

	return nil
}

func (s *packagesSyncer) Done() <-chan struct{} {
	return s.doneCh
}

// initStatuses initializes the "statuses" field from the current "localState".
// The "statuses" will be updated as the syncing progresses and will be
// periodically reported to the Server.
func (s *packagesSyncer) initStatuses() error {
	if s.localState == nil {
		return fmt.Errorf("cannot sync packages: %w", ErrPackagesStateProviderNotSet)
	}

	// Restore statuses that were previously stored in the local state.
	var err error
	s.statuses, err = s.localState.LastReportedStatuses()
	if err != nil {
		return err
	}
	if s.statuses == nil {
		// No statuses are stored locally (maybe first time), just start with empty.
		s.statuses = &protobufs.PackageStatuses{}
	}

	if s.statuses.Packages == nil {
		s.statuses.Packages = map[string]*protobufs.PackageStatus{}
	}

	// Report to the Server the "all" hash that we received from the Server so that
	// the Server knows we are processing the right offer.
	s.statuses.ServerProvidedAllPackagesHash = s.available.AllPackagesHash

	return nil
}

// doSync performs the actual syncing process.
func (s *packagesSyncer) doSync(ctx context.Context) {
	defer func() {
		// Once doSync returns  in a separate goroutine, make sure to release the
		// mutex so that a new syncing process can take place.
		s.mux.Unlock()
		// Close channel to signal that sync is done
		close(s.doneCh)
	}()

	hash, err := s.localState.AllPackagesHash()
	if err != nil {
		s.logger.Errorf(ctx, "Package syncing failed: %v", err)
		return
	}
	// A failed uninstall leaves the last successful hash unchanged. If the server
	// restores that offer, the hash matches even if reinstalling a package fails.
	// Keep retrying while there are failures or interrupted operations to resolve.
	if bytes.Equal(hash, s.available.AllPackagesHash) && !s.hasPackageFailureToRetry() {
		s.logger.Debugf(ctx, "All packages are already up to date.")
		return
	}

	failed := s.deleteUnneededLocalPackages(ctx)

	// Iterate through offered packages and sync them all from server.
	for name, pkg := range s.available.Packages {
		err := s.syncPackage(ctx, name, pkg)
		if err != nil {
			s.logger.Errorf(ctx, "Cannot sync package %s: %v", name, err)
			failed = true
		}
	}

	if !failed {
		// Update the "all" hash on success, so that next time Sync() does not thing,
		// unless a new hash is received from the Server.
		if err := s.localState.SetAllPackagesHash(s.available.AllPackagesHash); err != nil {
			s.logger.Errorf(ctx, "SetAllPackagesHash failed: %v", err)
		} else {
			s.logger.Debugf(ctx, "All packages are synced and up to date.")
		}
	} else {
		s.logger.Errorf(ctx, "Package syncing was not successful.")
	}

	_ = s.reportStatuses(ctx, true)
}

func (s *packagesSyncer) hasPackageFailureToRetry() bool {
	for name, status := range s.statuses.Packages {
		switch status.GetStatus() {
		case protobufs.PackageStatusEnum_PackageStatusEnum_Uninstalling,
			protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed:
			return true
		case protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed,
			protobufs.PackageStatusEnum_PackageStatusEnum_Installing,
			protobufs.PackageStatusEnum_PackageStatusEnum_Downloading:
			if _, offered := s.available.Packages[name]; offered {
				return true
			}
		}
	}
	return false
}

// syncPackage downloads the package from the server and installs it.
func (s *packagesSyncer) syncPackage(
	ctx context.Context,
	pkgName string,
	pkgAvail *protobufs.PackageAvailable,
) error {
	status := s.statuses.Packages[pkgName]
	if status == nil {
		// This package has no status. Create one.
		status = &protobufs.PackageStatus{
			Name: pkgName,
		}
		s.statuses.Packages[pkgName] = status
	}
	// Update the newly offered package Version and Hash
	status.ServerOfferedVersion = pkgAvail.Version
	status.ServerOfferedHash = pkgAvail.Hash

	pkgLocal, err := s.localState.PackageState(pkgName)
	if err != nil {
		err = fmt.Errorf("cannot read state for package %s: %v", pkgName, err)
		status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed
		status.ErrorMessage = err.Error()
		return err
	}

	mustCreate := !pkgLocal.Exists
	if pkgLocal.Exists {
		if status.Status == protobufs.PackageStatusEnum_PackageStatusEnum_Installed &&
			bytes.Equal(pkgLocal.Hash, pkgAvail.Hash) {
			// Clear any stale failures now that the local package matches the offer.
			status.ErrorMessage = ""
			status.AgentHasHash = pkgLocal.Hash
			status.AgentHasVersion = pkgLocal.Version
			s.logger.Debugf(ctx, "Package %s hash is unchanged, skipping", pkgName)
			return nil
		}
		if pkgLocal.Type != pkgAvail.Type {
			// Package is of wrong type. Need to re-create it. So, delete it.
			if err := s.localState.DeletePackage(pkgName); err != nil {
				err = fmt.Errorf("cannot delete existing version of package %s: %v", pkgName, err)
				status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed
				status.ErrorMessage = err.Error()
				return err
			}
			// And mark that it needs to be created.
			mustCreate = true
		}
	}

	// When the server re-offers a package after a failed or interrupted uninstall,
	// update its status for the new install attempt.
	if status.Status == protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed ||
		status.Status == protobufs.PackageStatusEnum_PackageStatusEnum_Uninstalling {
		status.ErrorMessage = ""
		if mustCreate {
			status.AgentHasVersion = ""
			status.AgentHasHash = nil
		} else {
			status.AgentHasVersion = pkgLocal.Version
			status.AgentHasHash = pkgLocal.Hash
		}
	}

	// Report that we are beginning to install it.
	status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_Installing
	_ = s.reportStatuses(ctx, true)

	if mustCreate {
		// Make sure the package exists.
		err = s.localState.CreatePackage(pkgName, pkgAvail.Type)
		if err != nil {
			err = fmt.Errorf("cannot create package %s: %v", pkgName, err)
			status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed
			status.ErrorMessage = err.Error()
			return err
		}
	}

	// Sync package file: ensure it exists or download it.
	err = s.syncPackageFile(ctx, pkgName, pkgAvail.File)
	if err == nil {
		// Only save the state on success, so that next sync does not retry this package.
		state := types.PackageState{
			Exists:  true,
			Type:    pkgAvail.Type,
			Hash:    pkgAvail.Hash,
			Version: pkgAvail.Version,
		}
		if err = s.localState.SetPackageState(pkgName, state); err == nil {
			status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_Installed
			status.ErrorMessage = ""
			status.AgentHasHash = pkgAvail.Hash
			status.AgentHasVersion = pkgAvail.Version
		}
	}

	if err != nil {
		status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_InstallFailed
		status.ErrorMessage = err.Error()
	}
	_ = s.reportStatuses(ctx, true)

	return err
}

// syncPackageFile downloads the package file from the server.
// If the file already exists and contents are
// unchanged, it is not downloaded again.
func (s *packagesSyncer) syncPackageFile(
	ctx context.Context, pkgName string, file *protobufs.DownloadableFile,
) error {
	shouldDownload, err := s.shouldDownloadFile(ctx, pkgName, file)
	if err == nil && shouldDownload {
		err = s.downloadFile(ctx, pkgName, file)
	}

	return err
}

// shouldDownloadFile returns true if the file should be downloaded.
func (s *packagesSyncer) shouldDownloadFile(ctx context.Context,
	packageName string,
	file *protobufs.DownloadableFile,
) (bool, error) {
	fileContentHash, err := s.localState.FileContentHash(packageName)

	if err != nil {
		err := fmt.Errorf("cannot calculate checksum of %s: %v", packageName, err)
		s.logger.Errorf(ctx, err.Error())
		return true, nil
	} else {
		// Compare the checksum of the file we have with what
		// we are offered by the server.
		if !bytes.Equal(fileContentHash, file.ContentHash) {
			s.logger.Debugf(ctx, "Package %s: file hash mismatch, will download.", packageName)
			return true, nil
		}
	}
	return false, nil
}

// downloadFile downloads the file from the server.
func (s *packagesSyncer) downloadFile(ctx context.Context, pkgName string, file *protobufs.DownloadableFile) error {
	status := s.statuses.Packages[pkgName]
	status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_Downloading
	status.ErrorMessage = ""
	_ = s.reportStatuses(ctx, true)

	s.logger.Debugf(ctx, "Downloading package %s file from %s", pkgName, file.DownloadUrl)

	req, err := http.NewRequestWithContext(ctx, "GET", file.DownloadUrl, nil)
	if err != nil {
		return fmt.Errorf("cannot download file from %s: %v", file.DownloadUrl, err)
	}

	if file.Headers != nil {
		for _, h := range file.Headers.Headers {
			req.Header.Add(h.GetKey(), h.GetValue())
		}
	}

	client, err := s.httpClientFactory(ctx, file)
	if err != nil {
		return fmt.Errorf("failed to create an HTTP Client to download file from %s: %v", file.DownloadUrl, err)
	}
	defer client.CloseIdleConnections()

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot download file from %s: %v", file.DownloadUrl, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cannot download file from %s, HTTP response=%v", file.DownloadUrl, resp.StatusCode)
	}

	// Package length is required to be able to report download percent.
	packageLength := -1
	if contentLength := resp.Header.Get("Content-Length"); contentLength != "" {
		if length, err := strconv.Atoi(contentLength); err == nil {
			packageLength = length
		}
	}
	// start the download reporter
	detailsReporter := newDownloadReporter(s.reporterInterval, packageLength)
	detailsReporter.report(ctx, s.updateDownloadDetails(pkgName))
	defer detailsReporter.stop()

	tr := io.TeeReader(resp.Body, detailsReporter)
	err = s.localState.UpdateContent(ctx, pkgName, file.GetDownloadUrl(), tr, file.ContentHash, file.Signature)
	if err != nil {
		return fmt.Errorf("failed to install/update the package %s downloaded from %s: %v", pkgName, file.DownloadUrl, err)
	}
	return nil
}

func (s *packagesSyncer) updateDownloadDetails(pkgName string) func(context.Context, protobufs.PackageDownloadDetails) error {
	return func(ctx context.Context, details protobufs.PackageDownloadDetails) error {
		status := s.statuses.Packages[pkgName]
		status.DownloadDetails = &details
		return s.reportStatuses(ctx, true)
	}
}

// deleteUnneededLocalPackages deletes local packages that are not
// needed anymore. This is done by comparing the local package state
// with the server's package state. It returns whether any operation failed.
func (s *packagesSyncer) deleteUnneededLocalPackages(ctx context.Context) bool {
	// Read the list of packages we have locally.
	localPackages, err := s.localState.Packages()
	if err != nil {
		s.logger.Errorf(ctx, "Cannot list local packages: %v", err)
		return true
	}

	failedUninstalls := make(map[string]struct{})
	for _, localPkg := range localPackages {
		// Do we have a package that is not offered?
		if _, offered := s.available.Packages[localPkg]; !offered {
			if err := s.uninstallPackage(ctx, localPkg); err != nil {
				s.logger.Errorf(ctx, "Cannot uninstall package %s: %v", localPkg, err)
				failedUninstalls[localPkg] = struct{}{}
			}
		}
	}

	// Remove stale status entries for unoffered packages that the uninstall loop
	// did not encounter. Keep entries for uninstalls that failed on this pass.
	for name := range s.statuses.Packages {
		_, offered := s.available.Packages[name]
		_, failed := failedUninstalls[name]
		if !offered && !failed {
			delete(s.statuses.Packages, name)
		}
	}

	return len(failedUninstalls) != 0
}

func (s *packagesSyncer) uninstallPackage(ctx context.Context, pkgName string) error {
	status := s.statuses.Packages[pkgName]
	// If there is no existing status, create one and recover the installed version
	// and hash from local state when available.
	if status == nil {
		status = &protobufs.PackageStatus{Name: pkgName}
		s.statuses.Packages[pkgName] = status
		local, err := s.localState.PackageState(pkgName)
		if err != nil {
			s.logger.Errorf(ctx, "Cannot read local state for package %s: %v", pkgName, err)
		} else if local.Exists {
			status.AgentHasVersion = local.Version
			status.AgentHasHash = local.Hash
		}
	}
	status.ServerOfferedVersion = ""
	status.ServerOfferedHash = nil
	status.ErrorMessage = ""
	status.DownloadDetails = nil
	status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_Uninstalling
	_ = s.reportStatuses(ctx, true)

	s.logger.Debugf(ctx, "Package %s is no longer needed, deleting.", pkgName)
	if err := s.localState.DeletePackage(pkgName); err != nil {
		status.Status = protobufs.PackageStatusEnum_PackageStatusEnum_UninstallFailed
		status.ErrorMessage = err.Error()
		return err
	}
	delete(s.statuses.Packages, pkgName)
	return nil
}

// reportStatuses saves the last reported statuses to provider and client state.
// If the client has ReportsPackageStatuses and sendImmediately is true, the statuses are scheduled to be
// sent to the server.
func (s *packagesSyncer) reportStatuses(ctx context.Context, sendImmediately bool) error {
	// Save it in the user-supplied state provider.
	if err := s.localState.SetLastReportedStatuses(s.statuses); err != nil {
		s.logger.Errorf(ctx, "Cannot save last reported statuses: %v", err)
		return err
	}

	// Also save it in our internal state (will be needed if the Server asks for it).
	if err := s.clientSyncedState.SetPackageStatuses(s.statuses); err != nil {
		s.logger.Errorf(ctx, "Cannot save client state: %v", err)
		return err
	}
	if s.clientSyncedState.Capabilities()&protobufs.AgentCapabilities_AgentCapabilities_ReportsPackageStatuses != 0 {
		s.sender.NextMessage().Update(
			func(msg *protobufs.AgentToServer) {
				msg.PackageStatuses = s.clientSyncedState.PackageStatuses()
			},
		)

		if sendImmediately {
			s.sender.ScheduleSend()
		}
	}
	return nil
}
