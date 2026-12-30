package internal

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/signing"
)

var (
	ErrAgentDescriptionMissing               = errors.New("AgentDescription is nil")
	ErrAgentDescriptionNoAttributes          = errors.New("AgentDescription has no attributes defined")
	ErrHealthMissing                         = errors.New("health is nil")
	ErrReportsEffectiveConfigNotSet          = errors.New("ReportsEffectiveConfig capability is not set")
	ErrReportsRemoteConfigNotSet             = errors.New("ReportsRemoteConfig capability is not set")
	ErrPackagesStateProviderNotSet           = errors.New("PackagesStateProvider must be set")
	ErrCapabilitiesNotSet                    = errors.New("Capabilities is not set")
	ErrAcceptsPackagesNotSet                 = errors.New("AcceptsPackages and ReportsPackageStatuses must be set")
	ErrAvailableComponentsMissing            = errors.New("AvailableComponents is nil")
	ErrReportsConnectionSettingsStatusNotSet = errors.New("ReportsConnectionSettingsStatus capability is not set")
	ErrPayloadVerifierMissing                = errors.New("PayloadTrustProvider must be set when RequiresPayloadTrustVerification capability is enabled")
	ErrPayloadVerifierWithoutCapability      = errors.New("PayloadTrustProvider set but RequiresPayloadTrustVerification capability is not enabled")
	ErrPayloadVerifierInit                   = errors.New("PayloadTrustProvider.Verifier failed at startup")
	ErrPayloadTrustProviderNoAnchor          = errors.New("PayloadTrustProvider returned no Verifier and does not support TOFU enrollment")
	ErrDialContextAndProxyURL                = errors.New("DialContext and ProxyURL cannot both be set")

	errAlreadyStarted                  = errors.New("already started")
	errCannotStopNotStarted            = errors.New("cannot stop because not started")
	errReportsPackageStatusesNotSet    = errors.New("ReportsPackageStatuses capability is not set")
	errLastConnectionSettingsHashEmpty = errors.New("LastConnectionSettingsHash is empty")
)

// ClientCommon contains the OpAMP logic that is common between WebSocket and
// plain HTTP transports.
type ClientCommon struct {
	Logger    types.Logger
	Callbacks types.Callbacks

	// Client state storage. This is needed if the Server asks to report the state.
	ClientSyncedState ClientSyncedState

	// PackagesStateProvider provides access to the local state of packages.
	PackagesStateProvider types.PackagesStateProvider

	// PackageSyncMutex makes sure only one package syncing operation happens at a time.
	PackageSyncMutex sync.Mutex

	// PayloadVerifier and PayloadTOFUEnroller come from
	// StartSettings.PayloadTrustProvider; at most one is set, and both are
	// nil when attestation is disabled. A successful TOFU enrollment
	// replaces the enroller with the enrolled Verifier. Once running, read
	// them via PayloadTrust: payloadTrustMu guards them.
	PayloadVerifier     signing.Verifier
	PayloadTOFUEnroller signing.TOFUEnroller
	payloadTrustMu      sync.Mutex

	// capabilitiesMu serializes capability updates, so SetCapabilities cannot
	// store a TOFU bit computed before a concurrent enrollment cleared it.
	capabilitiesMu sync.Mutex

	// The transport-specific sender.
	sender Sender

	// True if Start() is successful.
	isStarted bool

	// Cancellation func for background go routines.
	runCancel context.CancelFunc

	// True when stopping is in progress.
	isStoppingFlag  bool
	isStoppingMutex sync.RWMutex

	// Indicates that the Client is fully stopped.
	stoppedSignal chan struct{}

	// DownloadReporterInterval is the interval used to update a package's status while it is downloading.
	// It is set to 10s by default, a min value of 1s is forced.
	DownloadReporterInterval time.Duration
}

// NewClientCommon creates a new ClientCommon.
func NewClientCommon(logger types.Logger, sender Sender) ClientCommon {
	return ClientCommon{Logger: logger, sender: sender, stoppedSignal: make(chan struct{}, 1)}
}

func (c *ClientCommon) hasCapability(capability protobufs.AgentCapabilities) bool {
	return c.ClientSyncedState.Capabilities()&capability != 0
}

func (c *ClientCommon) validateCapabilities(capabilities protobufs.AgentCapabilities) error {
	if capabilities&protobufs.AgentCapabilities_AgentCapabilities_ReportsHealth != 0 && c.ClientSyncedState.Health() == nil {
		return ErrHealthMissing
	}
	if capabilities&protobufs.AgentCapabilities_AgentCapabilities_ReportsAvailableComponents != 0 && c.ClientSyncedState.AvailableComponents() == nil {
		return ErrAvailableComponentsMissing
	}
	if c.PackagesStateProvider != nil {
		if (capabilities&protobufs.AgentCapabilities_AgentCapabilities_AcceptsPackages == 0) ||
			(capabilities&protobufs.AgentCapabilities_AgentCapabilities_ReportsPackageStatuses == 0) {
			return ErrAcceptsPackagesNotSet
		}
	} else {
		if capabilities&protobufs.AgentCapabilities_AgentCapabilities_AcceptsPackages != 0 ||
			capabilities&protobufs.AgentCapabilities_AgentCapabilities_ReportsPackageStatuses != 0 {
			return ErrPackagesStateProviderNotSet
		}
	}
	requiresAttestation := capabilities&protobufs.AgentCapabilities_AgentCapabilities_RequiresPayloadTrustVerification != 0
	attestationConfigured := c.PayloadTrustEnabled()
	switch {
	case requiresAttestation && !attestationConfigured:
		return ErrPayloadVerifierMissing
	case !requiresAttestation && attestationConfigured:
		return ErrPayloadVerifierWithoutCapability
	}
	return nil
}

// PayloadTrust returns the Verifier and TOFUEnroller for a new connection.
func (c *ClientCommon) PayloadTrust() (signing.Verifier, signing.TOFUEnroller) {
	c.payloadTrustMu.Lock()
	defer c.payloadTrustMu.Unlock()
	return c.PayloadVerifier, c.PayloadTOFUEnroller
}

// PayloadTrustEnabled reports whether payload trust verification is enabled.
func (c *ClientCommon) PayloadTrustEnabled() bool {
	v, e := c.PayloadTrust()
	return v != nil || e != nil
}

const tofuCapability = protobufs.AgentCapabilities_AgentCapabilities_AcceptsPayloadTrustAnchorTOFU

// withTOFUCapability sets AcceptsPayloadTrustAnchorTOFU exactly while TOFU
// enrollment is pending. Once an anchor is pinned the server must not be asked
// for one again: a signer that cannot provide it would fail the connection.
func (c *ClientCommon) withTOFUCapability(caps protobufs.AgentCapabilities) protobufs.AgentCapabilities {
	if _, enroller := c.PayloadTrust(); enroller != nil {
		return caps | tofuCapability
	}
	return caps &^ tofuCapability
}

// dropTOFUCapability clears AcceptsPayloadTrustAnchorTOFU after enrollment,
// in the stored state and in the next message to the server.
func (c *ClientCommon) dropTOFUCapability() {
	c.capabilitiesMu.Lock()
	defer c.capabilitiesMu.Unlock()
	caps := c.ClientSyncedState.Capabilities() &^ tofuCapability
	if err := c.ClientSyncedState.SetCapabilities(&caps); err != nil {
		c.Logger.Errorf(context.Background(), "Cannot clear TOFU capability: %v", err)
		return
	}
	c.sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.Capabilities = uint64(caps)
	})
}

// promotingEnroller makes a successful enrollment replace the enroller with
// the enrolled Verifier, so later connections use the pinned anchor instead
// of enrolling again.
type promotingEnroller struct {
	inner  signing.TOFUEnroller
	common *ClientCommon
}

func (p *promotingEnroller) Enroll(anchorPEM []byte) (signing.Verifier, error) {
	v, err := p.inner.Enroll(anchorPEM)
	if err != nil {
		return nil, err
	}
	p.common.payloadTrustMu.Lock()
	p.common.PayloadVerifier = v
	p.common.PayloadTOFUEnroller = nil
	p.common.payloadTrustMu.Unlock()
	p.common.dropTOFUCapability()
	return v, nil
}

// trustAnchorValidityChecker is implemented by a Verifier that can check its
// trust anchor's validity period, such as [signing.LocalVerifier] or a type
// that embeds one.
type trustAnchorValidityChecker interface {
	CheckTrustAnchorValidity(now time.Time) error
}

// logTrustAnchorNotValidNow logs if no certificate of v's trust anchor is
// valid now, since every message would then fail verification. It does not
// fail Start: the clock may only be wrong at boot, and messages verify once
// it is corrected.
func (c *ClientCommon) logTrustAnchorNotValidNow(ctx context.Context, v signing.Verifier) {
	checker, ok := v.(trustAnchorValidityChecker)
	if !ok {
		return
	}
	if err := checker.CheckTrustAnchorValidity(time.Now()); err != nil {
		c.Logger.Errorf(ctx, "Payload trust anchor is not valid now; Server messages will be rejected until the clock is correct or the anchor is replaced: %v", err)
	}
}

// PrepareStart prepares the client state for the next Start() call.
// It returns an error if the client is already started, or if the settings are invalid.
func (c *ClientCommon) PrepareStart(
	ctx context.Context, settings types.StartSettings,
) error {
	if c.isStarted {
		return errAlreadyStarted
	}

	// DialContext replaces the dialing that proxying relies on, so the two
	// cannot be combined.
	if settings.DialContext != nil && settings.ProxyURL != "" {
		return ErrDialContextAndProxyURL
	}
	// Payload trust verification rejects a signed message for another agent.
	if settings.Callbacks.OnOtherAgentMessage != nil && settings.PayloadTrustProvider != nil {
		return errors.New("Callbacks.OnOtherAgentMessage cannot be combined with PayloadTrustProvider")
	}
	// Deprecated: Use client.SetCapabilities() instead.
	if settings.Capabilities != 0 {
		c.Logger.Errorf(ctx, "settings.Capabilities is deprecated, use client.SetCapabilities() instead")
		capabilities := settings.Capabilities
		// According to OpAMP spec this capability MUST be set, since all Agents MUST report status.
		capabilities |= protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus
		if err := c.ClientSyncedState.SetCapabilities(&capabilities); err != nil {
			return err
		}
	}
	if c.ClientSyncedState.Capabilities() == 0 {
		c.Logger.Errorf(ctx, "you must call client.SetCapabilities before start.")
		capabilities := protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus
		if err := c.ClientSyncedState.SetCapabilities(&capabilities); err != nil {
			return err
		}
		// We allow this to succeed for now, but later this will become an error.
		// TODO: https://github.com/open-telemetry/opamp-go/issues/407
		// return ErrCapabilitiesNotSet
	}

	if c.ClientSyncedState.AgentDescription() == nil {
		return ErrAgentDescriptionMissing
	}

	// Prepare package statuses.
	c.PackagesStateProvider = settings.PackagesStateProvider
	// A provider with no anchor yet must support TOFU enrollment.
	c.PayloadVerifier = nil
	c.PayloadTOFUEnroller = nil
	if settings.PayloadTrustProvider != nil {
		v, err := settings.PayloadTrustProvider.Verifier()
		if err != nil {
			return fmt.Errorf("%w: %w", ErrPayloadVerifierInit, err)
		}
		switch {
		case v != nil:
			c.PayloadVerifier = v
		default:
			enroller, ok := settings.PayloadTrustProvider.(signing.TOFUEnroller)
			if !ok {
				return ErrPayloadTrustProviderNoAnchor
			}
			c.PayloadTOFUEnroller = &promotingEnroller{inner: enroller, common: c}
		}
	}
	c.capabilitiesMu.Lock()
	caps := c.withTOFUCapability(c.ClientSyncedState.Capabilities())
	err := c.ClientSyncedState.SetCapabilities(&caps)
	c.capabilitiesMu.Unlock()
	if err != nil {
		return err
	}
	if err := c.validateCapabilities(caps); err != nil {
		return err
	}

	// Prepare remote config status.
	if settings.RemoteConfigStatus == nil {
		// RemoteConfigStatus is not provided. Start with empty.
		settings.RemoteConfigStatus = &protobufs.RemoteConfigStatus{
			Status: protobufs.RemoteConfigStatuses_RemoteConfigStatuses_UNSET,
		}
	}

	if err := c.ClientSyncedState.SetRemoteConfigStatus(settings.RemoteConfigStatus); err != nil {
		return err
	}

	var packageStatuses *protobufs.PackageStatuses
	if c.PackagesStateProvider != nil &&
		c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_AcceptsPackages) &&
		c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsPackageStatuses) {
		// Set package status from the value previously saved in the PackagesStateProvider.
		var err error
		packageStatuses, err = settings.PackagesStateProvider.LastReportedStatuses()
		if err != nil {
			return err
		}
	}

	if packageStatuses == nil {
		// PackageStatuses is not provided. Start with empty.
		packageStatuses = &protobufs.PackageStatuses{}
	}
	if err := c.ClientSyncedState.SetPackageStatuses(packageStatuses); err != nil {
		return err
	}

	// Prepare callbacks.
	c.Callbacks = settings.Callbacks
	c.Callbacks.SetDefaults()

	if c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsHeartbeat) && settings.HeartbeatInterval != nil {
		if err := c.sender.SetHeartbeatInterval(*settings.HeartbeatInterval); err != nil {
			return err
		}
	}

	if err := c.sender.SetInstanceUid(settings.InstanceUid); err != nil {
		return err
	}

	if settings.DownloadReporterInterval != nil && *settings.DownloadReporterInterval < time.Second {
		c.DownloadReporterInterval = time.Second
	} else if settings.DownloadReporterInterval != nil {
		c.DownloadReporterInterval = *settings.DownloadReporterInterval
	}

	if c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsConnectionSettingsStatus) && settings.LastConnectionSettingsStatus != nil {
		c.ClientSyncedState.SetConnectionSettingsStatus(settings.LastConnectionSettingsStatus)
	}

	// Logged last, once no check can still fail Start.
	if c.PayloadVerifier != nil {
		c.logTrustAnchorNotValidNow(ctx, c.PayloadVerifier)
	}
	return nil
}

// Stop stops the client. It returns an error if the client is not started.
func (c *ClientCommon) Stop(ctx context.Context) error {
	if !c.isStarted {
		return errCannotStopNotStarted
	}

	c.isStoppingMutex.Lock()
	cancelFunc := c.runCancel
	c.isStoppingFlag = true
	c.isStoppingMutex.Unlock()

	cancelFunc()

	// Wait until stopping is finished.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stoppedSignal:
	}
	return nil
}

// IsStopping returns true if Stop() was called.
func (c *ClientCommon) IsStopping() bool {
	c.isStoppingMutex.RLock()
	defer c.isStoppingMutex.RUnlock()
	return c.isStoppingFlag
}

// StartConnectAndRun initiates the connection with the Server and starts the
// background goroutine that handles the communication until client is stopped.
func (c *ClientCommon) StartConnectAndRun(runner func(ctx context.Context)) {
	// Create a cancellable context.
	runCtx, runCancel := context.WithCancel(context.Background())

	c.isStoppingMutex.Lock()
	defer c.isStoppingMutex.Unlock()

	if c.isStoppingFlag {
		// Stop() was called. Don't connect.
		runCancel()
		return
	}
	c.runCancel = runCancel
	c.isStarted = true

	go func() {
		defer func() {
			// We only return from runner() when we are instructed to stop.
			// When returning signal that we stopped.
			c.stoppedSignal <- struct{}{}
		}()

		runner(runCtx)
	}()
}

// PrepareFirstMessage prepares the initial state of NextMessage struct that client
// sends when it first establishes a connection with the Server.
func (c *ClientCommon) PrepareFirstMessage(ctx context.Context) error {
	cfg, err := c.Callbacks.GetEffectiveConfig(ctx)
	if err != nil {
		return err
	}

	// initially, do not send the full component state - just send the hash.
	// full state is available on request from the server using the corresponding ServerToAgent flag
	var availableComponents *protobufs.AvailableComponents
	if c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsAvailableComponents) {
		availableComponents = &protobufs.AvailableComponents{
			Hash: c.ClientSyncedState.AvailableComponents().GetHash(),
		}
	}

	var connectionSettingsStatus *protobufs.ConnectionSettingsStatus
	if c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsConnectionSettingsStatus) {
		connectionSettingsStatus = c.ClientSyncedState.ConnectionSettingsStatus()
	}

	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.AgentDescription = c.ClientSyncedState.AgentDescription()
			msg.EffectiveConfig = cfg
			msg.RemoteConfigStatus = c.ClientSyncedState.RemoteConfigStatus()
			msg.PackageStatuses = c.ClientSyncedState.PackageStatuses()
			msg.Capabilities = uint64(c.ClientSyncedState.Capabilities())
			msg.CustomCapabilities = c.ClientSyncedState.CustomCapabilities()
			msg.Flags = c.ClientSyncedState.Flags()
			msg.AvailableComponents = availableComponents
			msg.ConnectionSettingsStatus = connectionSettingsStatus
		},
	)
	return nil
}

// AgentDescription returns the current state of the AgentDescription.
func (c *ClientCommon) AgentDescription() *protobufs.AgentDescription {
	// Return a cloned copy to allow caller to do whatever they want with the result.
	return proto.Clone(c.ClientSyncedState.AgentDescription()).(*protobufs.AgentDescription)
}

// SetAgentDescription sends a status update to the Server with the new AgentDescription
// and remembers the AgentDescription in the client state so that it can be sent
// to the Server when the Server asks for it.
func (c *ClientCommon) SetAgentDescription(descr *protobufs.AgentDescription) error {
	// store the Agent description to send on reconnect
	if err := c.ClientSyncedState.SetAgentDescription(descr); err != nil {
		return err
	}
	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.AgentDescription = c.ClientSyncedState.AgentDescription()
		},
	)
	c.sender.ScheduleSend()
	return nil
}

func (c *ClientCommon) RequestConnectionSettings(request *protobufs.ConnectionSettingsRequest) error {
	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.ConnectionSettingsRequest = request
		},
	)
	c.sender.ScheduleSend()
	return nil
}

// SetConnectionSettingsStatus sends a status update to the Server with the new ConnectionSettingsStatus.
// It also remembers the new status in the client state so that it can be sent
// to the Server when the Server asks for it.
func (c *ClientCommon) SetConnectionSettingsStatus(status *protobufs.ConnectionSettingsStatus) error {
	if !c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsConnectionSettingsStatus) {
		return ErrReportsConnectionSettingsStatusNotSet
	}

	if status == nil {
		return errConnectionSettingsStatusMissing
	}

	if len(status.LastConnectionSettingsHash) == 0 {
		return errLastConnectionSettingsHashEmpty
	}

	oldStatus := c.ClientSyncedState.ConnectionSettingsStatus()
	if !updateStoredConnectionSettingsStatus(oldStatus, status) {
		return nil
	}

	if err := c.ClientSyncedState.SetConnectionSettingsStatus(status); err != nil {
		return err
	}

	c.sender.NextMessage().Update(func(msg *protobufs.AgentToServer) {
		msg.ConnectionSettingsStatus = c.ClientSyncedState.ConnectionSettingsStatus()
	})
	c.sender.ScheduleSend()

	return nil
}

// SetHealth sends a status update to the Server with the new agent health
// and remembers the health in the client state so that it can be sent
// to the Server when the Server asks for it.
func (c *ClientCommon) SetHealth(health *protobufs.ComponentHealth) error {
	// store the health to send on reconnect
	if err := c.ClientSyncedState.SetHealth(health); err != nil {
		return err
	}
	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.Health = c.ClientSyncedState.Health()
		},
	)
	c.sender.ScheduleSend()
	return nil
}

// UpdateEffectiveConfig fetches the current local effective config using
// GetEffectiveConfig callback and sends it to the Server using provided Sender.
func (c *ClientCommon) UpdateEffectiveConfig(ctx context.Context) error {
	if !c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsEffectiveConfig) {
		return ErrReportsEffectiveConfigNotSet
	}

	// Fetch the locally stored config.
	cfg, err := c.Callbacks.GetEffectiveConfig(ctx)
	if err != nil {
		return fmt.Errorf("GetEffectiveConfig failed: %w", err)
	}

	// Send it to the Server.
	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.EffectiveConfig = cfg
		},
	)
	// TODO: if this call is coming from OnMessage callback don't schedule the send
	// immediately, wait until the end of OnMessage to send one message only.
	c.sender.ScheduleSend()

	// Note that we do not store the EffectiveConfig anywhere else. It will be deleted
	// from NextMessage when the message is sent. This avoids storing EffectiveConfig
	// in memory for longer than it is needed.
	return nil
}

// SetRemoteConfigStatus sends a status update to the Server if the new RemoteConfigStatus
// is different from the status we already have in the state.
// It also remembers the new RemoteConfigStatus in the client state so that it can be
// sent to the Server when the Server asks for it.
func (c *ClientCommon) SetRemoteConfigStatus(status *protobufs.RemoteConfigStatus) error {
	if !c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig) {
		return ErrReportsRemoteConfigNotSet
	}

	if status.LastRemoteConfigHash == nil {
		return errLastRemoteConfigHashNil
	}

	statusChanged := !proto.Equal(c.ClientSyncedState.RemoteConfigStatus(), status)

	// Remember the new status.
	if err := c.ClientSyncedState.SetRemoteConfigStatus(status); err != nil {
		return err
	}

	if statusChanged {
		// Let the Server know about the new status.
		c.sender.NextMessage().Update(
			func(msg *protobufs.AgentToServer) {
				msg.RemoteConfigStatus = c.ClientSyncedState.RemoteConfigStatus()
			},
		)
		// TODO: if this call is coming from OnMessage callback don't schedule the send
		// immediately, wait until the end of OnMessage to send one message only.
		c.sender.ScheduleSend()
	}

	return nil
}

// SetPackageStatuses sends a status update to the Server if the new PackageStatuses
// are different from the ones we already have in the state.
// It also remembers the new PackageStatuses in the client state so that it can be
// sent to the Server when the Server asks for it.
func (c *ClientCommon) SetPackageStatuses(statuses *protobufs.PackageStatuses) error {
	if !c.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsPackageStatuses) {
		return errReportsPackageStatusesNotSet
	}

	if statuses.ServerProvidedAllPackagesHash == nil {
		return errServerProvidedAllPackagesHashNil
	}

	statusChanged := !proto.Equal(c.ClientSyncedState.PackageStatuses(), statuses)

	if err := c.ClientSyncedState.SetPackageStatuses(statuses); err != nil {
		return err
	}

	// Check if the new status is different from the previous.
	if statusChanged {
		// Let the Server know about the new status.

		c.sender.NextMessage().Update(
			func(msg *protobufs.AgentToServer) {
				msg.PackageStatuses = c.ClientSyncedState.PackageStatuses()
			},
		)
		// TODO: if this call is coming from OnMessage callback don't schedule the send
		// immediately, wait until the end of OnMessage to send one message only.
		c.sender.ScheduleSend()
	}

	return nil
}

// SetCustomCapabilities sends a message to the Server with the new custom capabilities.
func (c *ClientCommon) SetCustomCapabilities(customCapabilities *protobufs.CustomCapabilities) error {
	// store the customCapabilities to send
	if err := c.ClientSyncedState.SetCustomCapabilities(customCapabilities); err != nil {
		return err
	}
	// send the new customCapabilities to the Server
	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.CustomCapabilities = c.ClientSyncedState.CustomCapabilities()
		},
	)
	c.sender.ScheduleSend()
	return nil
}

func (c *ClientCommon) SetFlags(flags protobufs.AgentToServerFlags) {
	// store the flags to send
	c.ClientSyncedState.SetFlags(flags)

	// send the new flags to the Server
	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.Flags = uint64(flags)
		},
	)
	c.sender.ScheduleSend()
}

// SendCustomMessage sends the specified custom message to the server.
func (c *ClientCommon) SendCustomMessage(message *protobufs.CustomMessage) (messageSendingChannel chan struct{}, err error) {
	if message == nil {
		return nil, types.ErrCustomMessageMissing
	}
	if !c.ClientSyncedState.HasCustomCapability(message.Capability) {
		return nil, types.ErrCustomCapabilityNotSupported
	}

	hasCustomMessage := false
	sendingChan := c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			if msg.CustomMessage != nil {
				hasCustomMessage = true
			} else {
				msg.CustomMessage = message
			}
		},
	)

	if hasCustomMessage {
		return sendingChan, types.ErrCustomMessagePending
	}

	c.sender.ScheduleSend()

	return sendingChan, nil
}

// SetAvailableComponents sends a message to the server with the available components for the agent
func (c *ClientCommon) SetAvailableComponents(components *protobufs.AvailableComponents) error {
	if !c.isStarted {
		return c.ClientSyncedState.SetAvailableComponents(components)
	}

	if c.ClientSyncedState.Capabilities()&protobufs.AgentCapabilities_AgentCapabilities_ReportsAvailableComponents == 0 {
		return types.ErrReportsAvailableComponentsNotSet
	}

	if components == nil {
		return types.ErrAvailableComponentsMissing
	}

	if len(components.Hash) == 0 {
		return types.ErrNoAvailableComponentHash
	}

	// implement agent status compression, don't send the message if it hasn't changed from the previous message
	availableComponentsChanged := !proto.Equal(c.ClientSyncedState.AvailableComponents(), components)

	if availableComponentsChanged {
		if err := c.ClientSyncedState.SetAvailableComponents(components); err != nil {
			return err
		}

		// initially, do not send the full component state - just send the hash.
		// full state is available on request from the server using the corresponding ServerToAgent flag
		availableComponents := &protobufs.AvailableComponents{
			Hash: c.ClientSyncedState.AvailableComponents().GetHash(),
		}

		c.sender.NextMessage().Update(
			func(msg *protobufs.AgentToServer) {
				msg.AvailableComponents = availableComponents
			},
		)

		c.sender.ScheduleSend()
	}

	return nil
}

// SetCapabilities sends a message to the Server with the new capabilities.
func (c *ClientCommon) SetCapabilities(capabilities *protobufs.AgentCapabilities) error {
	if capabilities == nil {
		return nil
	}
	c.capabilitiesMu.Lock()
	defer c.capabilitiesMu.Unlock()

	// According to OpAMP spec this capability MUST be set, since all Agents MUST report status.
	*capabilities |= protobufs.AgentCapabilities_AgentCapabilities_ReportsStatus
	*capabilities = c.withTOFUCapability(*capabilities)

	// validate capabilities only if the client has been started as validation logic depends on
	// StartSettings being set.
	// validateCapabilities is called in PrepareStart() before Start() is called.
	if c.isStarted {
		if err := c.validateCapabilities(*capabilities); err != nil {
			return err
		}
	}
	// store the capabilities to send
	if err := c.ClientSyncedState.SetCapabilities(capabilities); err != nil {
		return err
	}
	// send the new customCapabilities to the Server
	c.sender.NextMessage().Update(
		func(msg *protobufs.AgentToServer) {
			msg.Capabilities = uint64(c.ClientSyncedState.Capabilities())
		},
	)
	c.sender.ScheduleSend()
	return nil
}
