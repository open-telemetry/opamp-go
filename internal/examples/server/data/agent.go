package data

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/open-telemetry/opamp-go/internal/examples/server/certman"
	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

const (
	CustomMessageHistorySize = 15
)

// Agent represents a connected Agent.
type Agent struct {
	// Some fields in this struct are exported so that we can render them in the UI.

	// Agent's instance id. This is an immutable field.
	InstanceId    InstanceId
	InstanceIdStr string

	// Connection to the Agent.
	conn types.Connection

	// mutex for the fields that follow it.
	mux sync.RWMutex

	// Agent's current status.
	Status *protobufs.AgentToServer

	// The time when the agent has started. Valid only if Status.Health.Up==true
	StartedAt time.Time

	// The time when the agent last reported status.
	LastSeenAt time.Time

	// Effective config reported by the Agent.
	EffectiveConfig string

	// Optional special remote config for this particular instance defined by
	// the user in the UI.
	CustomInstanceConfig string

	// Client certificate
	ClientCert                  *x509.Certificate
	ClientCertSha256Fingerprint string
	ClientCertOfferError        string

	// Custom message history
	CustomMessageHistory []string

	// Remote config that we will give to this Agent.
	remoteConfig *protobufs.AgentRemoteConfig

	// Channels to notify when this Agent's status is updated next time.
	statusUpdateWatchers []chan<- struct{}
}

func NewAgent(
	instanceId InstanceId,
	conn types.Connection,
) *Agent {
	agent := &Agent{InstanceId: instanceId, InstanceIdStr: uuid.UUID(instanceId).String(), conn: conn}
	agent.ClientCert, agent.ClientCertSha256Fingerprint = clientCertificate(conn.Connection())
	return agent
}

// clientCertificate returns the client-side certificate of a TLS connection
// and its fingerprint, to display in the UI.
func clientCertificate(conn net.Conn) (*x509.Certificate, string) {
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return nil, ""
	}
	peerCertificates := tlsConn.ConnectionState().PeerCertificates
	if len(peerCertificates) == 0 {
		return nil, ""
	}
	fingerprint := sha256.Sum256(peerCertificates[0].Raw)
	return peerCertificates[0], fmt.Sprintf("%X", fingerprint)
}

// updateClientCertificate shows the certificate of the connection carrying the
// Agent's latest message, which changes when an HTTP Agent rotates it.
func (agent *Agent) updateClientCertificate() {
	agent.mux.Lock()
	defer agent.mux.Unlock()
	agent.ClientCert, agent.ClientCertSha256Fingerprint = clientCertificate(agent.conn.Connection())
}

func (agent *Agent) ServiceName() string {
	return valueOrPlaceholder(agent.displayAttribute("service.name"))
}

func (agent *Agent) ServiceVersion() string {
	return valueOrPlaceholder(agent.displayAttribute("service.version"))
}

func (agent *Agent) HealthStatus() string {
	if agent.Status == nil || agent.Status.Health == nil {
		return "Unknown"
	}

	if agent.Status.Health.Healthy {
		return "Up"
	}

	return "Down"
}

func (agent *Agent) LastSeen() string {
	if agent.LastSeenAt.IsZero() {
		return ""
	}

	return agent.LastSeenAt.Format(time.RFC3339)
}

// Uptime returns how long the Agent has been up, computed from the start time
// it reported in its health status. Valid only while the Agent is healthy.
func (agent *Agent) Uptime() string {
	if agent.StartedAt.IsZero() {
		return ""
	}

	return time.Since(agent.StartedAt).Truncate(time.Second).String()
}

func (agent *Agent) displayAttribute(key string) string {
	if agent.Status == nil || agent.Status.AgentDescription == nil {
		return ""
	}

	for _, attr := range agent.Status.AgentDescription.IdentifyingAttributes {
		if attr.Key == key {
			return formatAnyValue(attr.Value)
		}
	}

	for _, attr := range agent.Status.AgentDescription.NonIdentifyingAttributes {
		if attr.Key == key {
			return formatAnyValue(attr.Value)
		}
	}

	return ""
}

func formatAnyValue(value *protobufs.AnyValue) string {
	if value == nil {
		return ""
	}

	switch v := value.GetValue().(type) {
	case *protobufs.AnyValue_StringValue:
		return v.StringValue
	case *protobufs.AnyValue_BoolValue:
		return fmt.Sprint(v.BoolValue)
	case *protobufs.AnyValue_IntValue:
		return fmt.Sprint(v.IntValue)
	case *protobufs.AnyValue_DoubleValue:
		return fmt.Sprint(v.DoubleValue)
	case *protobufs.AnyValue_BytesValue:
		return fmt.Sprintf("%x", v.BytesValue)
	default:
		// nil oneof (unset value) - return empty string rather than the proto text representation.
		return ""
	}
}

func valueOrPlaceholder(value string) string {
	if value == "" {
		return "Unknown"
	}

	return value
}

// cloneProto safely clones a proto message, returning nil if the input is nil
// (avoiding the nil type assertion panic that proto.Clone(nil).(*T) would cause).
func cloneProto[T any, PT interface {
	proto.Message
	*T
}](m PT) PT {
	if m == nil {
		return nil
	}
	return proto.Clone(m).(PT)
}

// CloneReadonly returns a copy of the Agent that is safe to read.
// Functions that modify the Agent should not be called on the cloned copy.
func (agent *Agent) CloneReadonly() *Agent {
	agent.mux.RLock()
	defer agent.mux.RUnlock()
	return &Agent{
		InstanceId:                  agent.InstanceId,
		InstanceIdStr:               uuid.UUID(agent.InstanceId).String(),
		Status:                      cloneProto[protobufs.AgentToServer](agent.Status),
		EffectiveConfig:             agent.EffectiveConfig,
		CustomInstanceConfig:        agent.CustomInstanceConfig,
		remoteConfig:                cloneProto[protobufs.AgentRemoteConfig](agent.remoteConfig),
		StartedAt:                   agent.StartedAt,
		LastSeenAt:                  agent.LastSeenAt,
		ClientCert:                  agent.ClientCert,
		ClientCertOfferError:        agent.ClientCertOfferError,
		ClientCertSha256Fingerprint: agent.ClientCertSha256Fingerprint,
		CustomMessageHistory:        agent.CustomMessageHistory,
	}
}

// UpdateStatus updates the status of the Agent struct based on the newly received
// status report and sets appropriate fields in the response message to be sent
// to the Agent.
func (agent *Agent) UpdateStatus(
	statusMsg *protobufs.AgentToServer,
	response *protobufs.ServerToAgent,
) {
	agent.mux.Lock()
	agent.LastSeenAt = time.Now().UTC()

	httpConn, polls := agent.conn.(*httpAgentConnection)
	if polls && httpConn.replay(statusMsg, response) {
		// The client retried a request whose response it did not receive.
		agent.mux.Unlock()
		return
	}

	agent.processStatusUpdate(statusMsg, response)

	if statusMsg.ConnectionSettingsRequest != nil {
		agent.processConnectionSettingsRequest(statusMsg.ConnectionSettingsRequest.Opamp, response)
	}

	if statusMsg.CustomMessage != nil {
		agent.processCustomMessage(statusMsg)
	}

	statusUpdateWatchers := agent.statusUpdateWatchers
	agent.statusUpdateWatchers = nil
	if polls {
		if received := httpConn.deliver(statusMsg, response); received != nil {
			statusUpdateWatchers = append(statusUpdateWatchers, received)
		}
	}

	agent.mux.Unlock()

	// Notify watcher outside mutex to avoid blocking the mutex for too long.
	notifyStatusWatchers(statusUpdateWatchers)
}

func (agent *Agent) processCustomMessage(statusMsg *protobufs.AgentToServer) {
	formattedMessage := fmt.Sprintf(
		"[%s] capability=%s, type=%s, data=%s",
		time.Now().Format(time.DateTime),
		statusMsg.CustomMessage.Capability,
		statusMsg.CustomMessage.Type,
		string(statusMsg.CustomMessage.Data),
	)

	agent.CustomMessageHistory = append(agent.CustomMessageHistory, formattedMessage)

	if len(agent.CustomMessageHistory) > CustomMessageHistorySize {
		agent.CustomMessageHistory = agent.CustomMessageHistory[len(agent.CustomMessageHistory)-CustomMessageHistorySize:]
	}
}

func (agent *Agent) SendCustomMessage(customMsg *protobufs.ServerToAgent) {
	agent.mux.Lock()
	defer agent.mux.Unlock()

	agent.SendToAgent(customMsg)
}

func notifyStatusWatchers(statusUpdateWatchers []chan<- struct{}) {
	// Notify everyone who is waiting on this Agent's status updates.
	for _, ch := range statusUpdateWatchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (agent *Agent) updateAgentDescription(newStatus *protobufs.AgentToServer) (agentDescrChanged bool) {
	prevStatus := agent.Status

	if agent.Status == nil {
		// First time this Agent reports a status, remember it.
		agent.Status = newStatus
		agentDescrChanged = true
	} else {
		// Not a new Agent. Update the Status.
		agent.Status.SequenceNum = newStatus.SequenceNum

		// Check what's changed in the AgentDescription.
		if newStatus.AgentDescription != nil {
			// If the AgentDescription field is set it means the Agent tells us
			// something is changed in the field since the last status report
			// (or this is the first report).
			// Make full comparison of previous and new descriptions to see if it
			// really is different.
			if prevStatus != nil && proto.Equal(prevStatus.AgentDescription, newStatus.AgentDescription) {
				// Agent description didn't change.
				agentDescrChanged = false
			} else {
				// Yes, the description is different, update it.
				agent.Status.AgentDescription = newStatus.AgentDescription
				agentDescrChanged = true
			}
		} else {
			// AgentDescription field is not set, which means description didn't change.
			agentDescrChanged = false
		}

		// Update remote config status if it is included and is different from what we have.
		if newStatus.RemoteConfigStatus != nil &&
			!proto.Equal(agent.Status.RemoteConfigStatus, newStatus.RemoteConfigStatus) {
			agent.Status.RemoteConfigStatus = newStatus.RemoteConfigStatus
		}
	}
	return agentDescrChanged
}

func (agent *Agent) updateHealth(newStatus *protobufs.AgentToServer) {
	if newStatus.Health == nil {
		return
	}

	agent.Status.Health = newStatus.Health

	if agent.Status != nil && agent.Status.Health != nil && agent.Status.Health.Healthy {
		agent.StartedAt = time.Unix(0, int64(agent.Status.Health.StartTimeUnixNano)).UTC()
	}
}

func (agent *Agent) updateRemoteConfigStatus(newStatus *protobufs.AgentToServer) {
	// Update remote config status if it is included and is different from what we have.
	if newStatus.RemoteConfigStatus != nil {
		agent.Status.RemoteConfigStatus = newStatus.RemoteConfigStatus
	}
}

func (agent *Agent) updateStatusField(newStatus *protobufs.AgentToServer) (agentDescrChanged bool) {
	if agent.Status == nil {
		// First time this Agent reports a status, remember it.
		agent.Status = newStatus
		agentDescrChanged = true
	}

	agentDescrChanged = agent.updateAgentDescription(newStatus) || agentDescrChanged
	agent.updateRemoteConfigStatus(newStatus)
	agent.updateHealth(newStatus)

	return agentDescrChanged
}

func (agent *Agent) updateEffectiveConfig(
	newStatus *protobufs.AgentToServer,
	response *protobufs.ServerToAgent,
) {
	// Update effective config if provided.
	if newStatus.EffectiveConfig != nil {
		if newStatus.EffectiveConfig.ConfigMap != nil {
			agent.Status.EffectiveConfig = newStatus.EffectiveConfig

			// Convert to string for displaying purposes.
			agent.EffectiveConfig = ""
			for _, cfg := range newStatus.EffectiveConfig.ConfigMap.ConfigMap {
				// TODO: we just concatenate parts of effective config as a single
				// blob to show in the UI. A proper approach is to keep the effective
				// config as a set and show the set in the UI.
				agent.EffectiveConfig = agent.EffectiveConfig + string(cfg.Body)
			}
		}
	}
}

func (agent *Agent) hasCapability(capability protobufs.AgentCapabilities) bool {
	return agent.Status.Capabilities&uint64(capability) != 0
}

func (agent *Agent) processStatusUpdate(
	newStatus *protobufs.AgentToServer,
	response *protobufs.ServerToAgent,
) {
	// We don't have any status for this Agent, or we lost the previous status update from the Agent, so our
	// current status is not up-to-date.
	lostPreviousUpdate := (agent.Status == nil) || (agent.Status != nil && agent.Status.SequenceNum+1 != newStatus.SequenceNum)

	agentDescrChanged := agent.updateStatusField(newStatus)

	// Check if any fields were omitted in the status report.
	effectiveConfigOmitted := newStatus.EffectiveConfig == nil &&
		agent.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsEffectiveConfig)

	packageStatusesOmitted := newStatus.PackageStatuses == nil &&
		agent.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsPackageStatuses)

	remoteConfigStatusOmitted := newStatus.RemoteConfigStatus == nil &&
		agent.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig)

	healthOmitted := newStatus.Health == nil &&
		agent.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsHealth)

	// True if the status was not fully reported.
	statusIsCompressed := effectiveConfigOmitted || packageStatusesOmitted || remoteConfigStatusOmitted || healthOmitted

	if statusIsCompressed && lostPreviousUpdate {
		// The status message is not fully set in the message that we received, but we lost the previous
		// status update. Request full status update from the agent.
		response.Flags |= uint64(protobufs.ServerToAgentFlags_ServerToAgentFlags_ReportFullState)
	}

	configChanged := false
	// Agent description is changed.
	if agentDescrChanged {
		// Only need to check if config has changed if the agent is able to accept a new config
		if agent.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig) {
			// We need to recalculate the config.
			configChanged = agent.calcRemoteConfig()
			if agent.Status.RemoteConfigStatus != nil {
				configChanged = configChanged || !bytes.Equal(agent.Status.RemoteConfigStatus.LastRemoteConfigHash, agent.remoteConfig.ConfigHash)
			}
		}

		// calcConnectionSettings currently only sets OwnMetrics
		if agent.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_ReportsOwnMetrics) {
			agent.calcConnectionSettings(response)
		}
	}

	// If remote config is changed and different from what the Agent has then
	// send the new remote config to the Agent.
	if agent.hasCapability(protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig) && configChanged {
		// The new status resulted in a change in the config of the Agent or the Agent
		// does not have this config (hash is different). Send the new config the Agent.
		response.RemoteConfig = agent.remoteConfig
	}

	agent.updateEffectiveConfig(newStatus, response)
}

// SetCustomConfig sets a custom config for this Agent.
// notifyWhenConfigIsApplied channel is notified after the remote config is applied
// to the Agent and after the Agent reports back the effective config.
// If the provided config is equal to the current remoteConfig of the Agent
// then we will not send any config to the Agent and notifyWhenConfigIsApplied channel
// will be notified immediately. This requires that notifyWhenConfigIsApplied channel
// has a buffer size of at least 1.
func (agent *Agent) SetCustomConfig(
	config *protobufs.AgentConfigMap,
	notifyWhenConfigIsApplied chan<- struct{},
) {
	agent.mux.Lock()

	agent.CustomInstanceConfig = string(config.ConfigMap[""].Body)

	configChanged := agent.calcRemoteConfig()
	if configChanged {
		msg := &protobufs.ServerToAgent{
			RemoteConfig: agent.remoteConfig,
		}
		if conn, ok := agent.conn.(*httpAgentConnection); ok && conn.enqueue(msg, notifyWhenConfigIsApplied) {
			agent.mux.Unlock()
			return
		}
		if notifyWhenConfigIsApplied != nil {
			// The caller wants to be notified when the Agent reports a status
			// update next time. This is typically used in the UI to wait until
			// the configuration changes are propagated successfully to the Agent.
			agent.statusUpdateWatchers = append(
				agent.statusUpdateWatchers,
				notifyWhenConfigIsApplied,
			)
		}
		agent.mux.Unlock()

		agent.SendToAgent(msg)
	} else {
		agent.mux.Unlock()

		if notifyWhenConfigIsApplied != nil {
			// No config change. We are not going to send config to the Agent and
			// as a result we do not expect status update from the Agent, so we will
			// just notify the waiter that the config change is done.
			notifyWhenConfigIsApplied <- struct{}{}
		}
	}
}

// calcRemoteConfig calculates the remote config for this Agent. It returns true if
// the calculated new config is different from the existing config stored in
// Agent.remoteConfig.
func (agent *Agent) calcRemoteConfig() bool {
	hash := sha256.New()

	cfg := protobufs.AgentRemoteConfig{
		Config: &protobufs.AgentConfigMap{
			ConfigMap: map[string]*protobufs.AgentConfigObject{},
		},
	}

	// Add the custom config for this particular Agent instance. Use empty
	// string as the config file name.
	cfg.Config.ConfigMap[""] = &protobufs.AgentConfigObject{
		Body: []byte(agent.CustomInstanceConfig),
	}

	// Calculate the hash.
	for k, v := range cfg.Config.ConfigMap {
		hash.Write([]byte(k))
		hash.Write(v.Body)
		hash.Write([]byte(v.ContentType))
	}

	cfg.ConfigHash = hash.Sum(nil)

	configChanged := !isEqualRemoteConfig(agent.remoteConfig, &cfg)

	agent.remoteConfig = &cfg

	return configChanged
}

func isEqualRemoteConfig(c1, c2 *protobufs.AgentRemoteConfig) bool {
	if c1 == c2 {
		return true
	}
	if c1 == nil || c2 == nil {
		return false
	}
	return isEqualConfigSet(c1.Config, c2.Config)
}

func isEqualConfigSet(c1, c2 *protobufs.AgentConfigMap) bool {
	if c1 == c2 {
		return true
	}
	if c1 == nil || c2 == nil {
		return false
	}
	if len(c1.ConfigMap) != len(c2.ConfigMap) {
		return false
	}
	for k, v1 := range c1.ConfigMap {
		v2, ok := c2.ConfigMap[k]
		if !ok {
			return false
		}
		if !isEqualConfigFile(v1, v2) {
			return false
		}
	}
	return true
}

func isEqualConfigFile(f1, f2 *protobufs.AgentConfigObject) bool {
	if f1 == f2 {
		return true
	}
	if f1 == nil || f2 == nil {
		return false
	}
	return bytes.Compare(f1.Body, f2.Body) == 0 && f1.ContentType == f2.ContentType
}

func (agent *Agent) calcConnectionSettings(response *protobufs.ServerToAgent) {
	// Here we can use Agent's description to send the appropriate connection
	// settings to the Agent.
	// In this simple example the connection settings do not depend on the
	// Agent description, so we jst set them directly.

	response.ConnectionSettings = &protobufs.ConnectionSettingsOffers{
		Hash:  nil, // TODO: calc has from settings.
		Opamp: nil,
		OwnMetrics: &protobufs.TelemetryConnectionSettings{
			// We just hard-code this to a port on a localhost on which we can
			// run an Otel Collector for demo purposes. With real production
			// servers this should likely point to an OTLP backend.
			DestinationEndpoint: "http://localhost:4318/v1/metrics",
		},
		OwnTraces:        nil,
		OwnLogs:          nil,
		OtherConnections: nil,
	}
	response.ConnectionSettings.Hash = toHash(response.ConnectionSettings)
}

// SendToAgent pushes msg to the Agent, addressed to its instance UID as the
// spec requires; attested connections reject a push without one.
func (agent *Agent) SendToAgent(msg *protobufs.ServerToAgent) {
	if len(msg.InstanceUid) == 0 {
		msg.InstanceUid = agent.InstanceId[:]
	}
	agent.conn.Send(context.Background(), msg)
}

func (agent *Agent) OfferConnectionSettings(offers *protobufs.ConnectionSettingsOffers) {
	agent.SendToAgent(
		&protobufs.ServerToAgent{
			ConnectionSettings: offers,
		},
	)
}

func (agent *Agent) addErrorResponse(errMsg string, response *protobufs.ServerToAgent) {
	logger.Println(errMsg)
	if response.ErrorResponse == nil {
		response.ErrorResponse = &protobufs.ServerErrorResponse{
			Type:         protobufs.ServerErrorResponseType_ServerErrorResponseType_BadRequest,
			ErrorMessage: errMsg,
			Details:      nil,
		}
	} else if response.ErrorResponse.Type == protobufs.ServerErrorResponseType_ServerErrorResponseType_BadRequest {
		// Append this error message to the existing error message.
		response.ErrorResponse.ErrorMessage += errMsg
	} else {
		// Can't report it since it is a different error type.
		// TODO: consider adding support for reporting multiple errors of different type in the response.
	}
}

func (agent *Agent) processConnectionSettingsRequest(
	request *protobufs.OpAMPConnectionSettingsRequest, response *protobufs.ServerToAgent,
) {
	if request == nil || request.CertificateRequest == nil {
		return
	}

	csrDer, _ := pem.Decode(request.CertificateRequest.Csr)
	if csrDer == nil {
		agent.addErrorResponse("Failed to decode PEM certificate request", response)
		return
	}

	csr, err := x509.ParseCertificateRequest(csrDer.Bytes)
	if err != nil {
		agent.addErrorResponse("Failed to parse received certificate request: "+err.Error(), response)
		return
	}

	if csr.CheckSignature() != err {
		agent.addErrorResponse("Certificate request signature check failed: "+err.Error(), response)
		return
	}

	// Verify the CSR's details and decide if we want to honor the request.
	// For example verify the CommonName.
	if csr.Subject.CommonName != "OpAMP Example Client" {
		agent.addErrorResponse("Invalid CommonName in certificate request", response)
		return
	}

	// Create a new certificate for the agent.
	certificate, err := certman.CreateClientTLSCertFromCSR(csr)
	if err != nil {
		agent.addErrorResponse("Failed to create client certificate from CSR: "+err.Error(), response)
		return
	}

	// Create an offer for the agent.
	if response.ConnectionSettings == nil {
		response.ConnectionSettings = &protobufs.ConnectionSettingsOffers{}
	}
	response.ConnectionSettings.Opamp = &protobufs.OpAMPConnectionSettings{
		Certificate: certificate,
	}
	response.ConnectionSettings.Hash = toHash(response.ConnectionSettings)
}
