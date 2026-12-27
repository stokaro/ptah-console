package hosted

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"

	"github.com/stokaro/ptah-console/internal/agentlink"
	"github.com/stokaro/ptah-console/internal/auth/accounts"
	"github.com/stokaro/ptah-console/internal/server"
)

type peerListener struct {
	listener net.Listener
	server   *http.Server
	peers    *agentlink.Peers
}

func (o Options) listenForPeers(agents *agents, config *accounts.Config) (*peerListener, error) {
	hasConnectors := slices.ContainsFunc(config.NativeTargets, func(target accounts.NativeTarget) bool { return target.Connector != nil })
	if o.stateDB == nil || (agents == nil && !hasConnectors) {
		return nil, nil
	}
	if o.PeerAddress == "" || o.PeerServerName == "" || o.PeerCertFile == "" || o.PeerKeyFile == "" || o.PeerCAFile == "" {
		return nil, errors.New("shared sessions with agents need a Pod IP and mutually authenticated peer TLS")
	}
	cert, err := tls.LoadX509KeyPair(o.PeerCertFile, o.PeerKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load the console peer TLS certificate: %w", err)
	}
	pem, err := os.ReadFile(o.PeerCAFile) // #nosec G304 -- the peer CA file is chosen by the installer.
	if err != nil {
		return nil, fmt.Errorf("read the console peer CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("the console peer CA holds no PEM certificate")
	}
	peers, err := agentlink.NewPeers(o.stateDB, config.InstallationID, o.SessionGeneration, o.PeerAddress, o.PeerPort, &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: o.PeerServerName, Certificates: []tls.Certificate{cert},
	})
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(o.PeerAddress, strconv.Itoa(o.PeerPort)))
	if err != nil {
		return nil, fmt.Errorf("listen for console replicas: %w", err)
	}
	var hub *agentlink.Hub
	if agents != nil {
		hub = agents.hub
		hub.SetPeers(peers)
	}
	httpServer := server.NewHTTPServer(peers.Handler(hub), &tls.Config{
		MinVersion: tls.VersionTLS13, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert,
		Certificates: []tls.Certificate{cert},
	}, o.Logger)
	return &peerListener{listener: listener, server: httpServer, peers: peers}, nil
}
