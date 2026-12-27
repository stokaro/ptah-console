package connector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

var targetID = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// Options contain the connector's two fixed destinations.
type Options struct {
	ConsoleURL string
	ConsoleCA  string
	TargetID   string
	APIAddress string
	Credential string
	Logger     *slog.Logger
}

// IssueCredential draws a credential and its console-side verifier.
func IssueCredential() (secret, verifier string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	secret = base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(secret))
	return secret, hex.EncodeToString(sum[:]), nil
}

// Run opens an outbound channel and accepts stream invitations for the
// configured API server. It never accepts a destination from the console.
func Run(ctx context.Context, options Options) error {
	address, err := channelAddress(options.ConsoleURL, options.TargetID)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(options.APIAddress)
	if err != nil || host == "" || !validPort(port) {
		return errors.New("connector: API address must name a host and TCP port")
	}
	data, err := readFile(options.ConsoleCA, 1<<20)
	if err != nil {
		return fmt.Errorf("connector: read console CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data) {
		return errors.New("connector: console CA file holds no PEM certificate")
	}
	if _, err := credential(options.Credential); err != nil {
		return err
	}
	if options.Logger == nil {
		options.Logger = slog.New(slog.DiscardHandler)
	}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for ctx.Err() == nil {
		secret, err := credential(options.Credential)
		if err == nil {
			err = connectChannel(ctx, client, address, options.APIAddress, secret)
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			options.Logger.Warn("connector channel ended", "error", err)
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	return nil
}

func channelAddress(origin, target string) (string, error) {
	console, err := url.Parse(origin)
	if err != nil || console.Scheme != "https" || console.Hostname() == "" || console.User != nil ||
		console.RawQuery != "" || console.ForceQuery || console.Fragment != "" || (console.Path != "" && console.Path != "/") {
		return "", errors.New("connector: the console URL must be an HTTPS origin")
	}
	if !targetID.MatchString(target) {
		return "", errors.New("connector: target ID must be a DNS label")
	}
	return "https://" + console.Host + ChannelPath(target), nil
}

func validPort(port string) bool {
	number, err := strconv.Atoi(port)
	return err == nil && number > 0 && number <= 65535
}

func readFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path) // #nosec G304 -- these files are chosen by the installer.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds the size limit")
	}
	return data, nil
}

func credential(path string) (string, error) {
	data, err := readFile(path, 256)
	if err != nil {
		return "", fmt.Errorf("connector: read credential: %w", err)
	}
	raw := strings.TrimRight(string(data), "\r\n")
	if !validSecret(raw) {
		return "", errors.New("connector: invalid credential file")
	}
	return raw, nil
}

func connectChannel(ctx context.Context, client *http.Client, address, destination, secret string) error {
	setup, cancelSetup := context.WithTimeout(ctx, ticketLifetime)
	socket, response, err := websocket.Dial(setup, address, &websocket.DialOptions{
		HTTPClient:   client,
		HTTPHeader:   http.Header{"Authorization": {"Bearer " + secret}},
		Subprotocols: []string{channelProtocol},
	})
	cancelSetup()
	if err != nil {
		if response != nil {
			// A refused upgrade can contain arbitrary server headers.
			_ = response.Body.Close()
			return fmt.Errorf("connector: console refused the channel (%d)", response.StatusCode)
		}
		return err
	}
	if socket.Subprotocol() != channelProtocol {
		_ = socket.CloseNow()
		return errors.New("connector: the console did not accept the channel protocol")
	}
	ctx, cancel := context.WithCancel(ctx)
	conn := newCarrier(ctx, socket)
	defer func() { _ = conn.Close() }()
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	id, err := readChannelID(conn)
	if err != nil {
		return err
	}
	session, err := yamux.Server(conn, muxConfig())
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	slots := make(chan struct{}, maxStreams)
	for {
		stream, err := session.AcceptStreamWithContext(ctx)
		if err != nil {
			return err
		}
		if session.NumStreams() > maxStreams {
			return errors.New("connector: the console exceeded the channel stream limit")
		}
		select {
		case slots <- struct{}{}:
			workers.Go(func() {
				defer func() { <-slots }()
				bridge(ctx, stream, id, destination)
			})
		default:
			_ = stream.Close()
		}
	}
}

func bridge(ctx context.Context, stream *yamux.Stream, id channelID, destination string) {
	defer func() { _ = stream.Close() }()
	deadline, err := readInvitation(stream, id)
	if err != nil {
		return
	}
	setup, cancel := context.WithDeadline(ctx, deadline)
	apiServer, err := (&net.Dialer{}).DialContext(setup, "tcp", destination)
	cancel()
	if err != nil {
		return
	}
	defer func() { _ = apiServer.Close() }()
	_ = stream.SetWriteDeadline(deadline)
	if _, err := stream.Write([]byte{streamReady}); err != nil {
		return
	}
	_ = stream.SetDeadline(time.Time{})
	interrupt := func() {
		_ = stream.SetDeadline(time.Now())
		_ = apiServer.Close()
	}
	stop := context.AfterFunc(ctx, interrupt)
	defer stop()
	other := make(chan struct{})
	go func() {
		defer close(other)
		_, _ = io.Copy(stream, apiServer)
		interrupt()
	}()
	_, _ = io.Copy(apiServer, stream)
	interrupt()
	<-other
}
