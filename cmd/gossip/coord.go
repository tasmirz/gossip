package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/tasmirz/gossip/pkg/coord"
	"github.com/tasmirz/gossip/pkg/tunnel"
)

type coordCredential struct {
	ProjectID   string `json:"project_id"`
	PrincipalID string `json:"principal_id"`
	Token       string `json:"token"`
}

func coordDefaultDB() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return filepath.Join(".local", "gossip", "coord.db")
	}
	return filepath.Join(dir, "gossip", "coord.db")
}

func coordDefaultOutboxPath(credential coordCredential) string {
	digest := sha256.Sum256([]byte(credential.ProjectID + "\x00" + credential.PrincipalID + "\x00" + credential.Token))
	return filepath.Join(filepath.Dir(coordDefaultDB()), "outbox", hex.EncodeToString(digest[:])+".db")
}

func readCoordCredential(path string) (coordCredential, error) {
	var c coordCredential
	if path == "" {
		return c, errors.New("credential file is required")
	}
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return c, err
	}
	if !pathInfo.Mode().IsRegular() {
		return c, errors.New("credential path must be a private regular file, not a symlink or special file")
	}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return c, err
	}
	if !os.SameFile(pathInfo, info) {
		return c, errors.New("credential file changed while it was being opened")
	}
	if err = validatePrivateCredentialInfo(info); err != nil {
		return c, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(data, &c); err != nil {
		return c, err
	}
	if c.ProjectID == "" || c.PrincipalID == "" || c.Token == "" {
		return c, errors.New("invalid coordination credential")
	}
	return c, nil
}

func validatePrivateCredentialInfo(info os.FileInfo) error {
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return errors.New("credential file must be a private regular file")
	}
	return nil
}

func certificateFingerprint(path string) (string, error) {
	if path == "" {
		return "", errors.New("client certificate file is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return "", errors.New("invalid client certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:]), nil
}
func credentialOutput(path string) (*os.File, error) {
	if path == "" {
		return nil, errors.New("credential file is required")
	}
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
}
func writeCoordCredential(f *os.File, project string, c coord.Credential) error {
	err := json.NewEncoder(f).Encode(coordCredential{ProjectID: project, PrincipalID: c.PrincipalID, Token: c.Token})
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func expiryTimestamp(lifetime time.Duration) int64 {
	if lifetime == 0 {
		return 0
	}
	return time.Now().Add(lifetime).UnixMilli()
}

// preparedFile writes the private credential durably before attempting mutation.
func preparedFile(path, project string, resume bool) (coordCredential, error) {
	if resume {
		c, err := readCoordCredential(path)
		if err != nil {
			return c, err
		}
		if project != "" && c.ProjectID != project {
			return c, errors.New("credential belongs to another project")
		}
		return c, nil
	}
	id, credential, err := coord.PrepareCredential(project)
	if err != nil {
		return coordCredential{}, err
	}
	f, err := credentialOutput(path)
	if err != nil {
		return coordCredential{}, err
	}
	if err = writeCoordCredential(f, id, credential); err != nil {
		os.Remove(path)
		return coordCredential{}, err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return coordCredential{}, fmt.Errorf("credential retained at %s; directory sync failed: %w", path, err)
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		return coordCredential{}, fmt.Errorf("credential retained at %s; directory sync failed: %w", path, syncErr)
	}
	if closeErr != nil {
		return coordCredential{}, fmt.Errorf("credential retained at %s; directory close failed: %w", path, closeErr)
	}
	return coordCredential{ProjectID: id, PrincipalID: credential.PrincipalID, Token: credential.Token}, nil
}
func runCoordInit(args []string) error {
	fs := flag.NewFlagSet("coord-init", flag.ContinueOnError)
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	socket := fs.String("socket", "", "private local coordination daemon socket")
	name := fs.String("name", "", "project name")
	owner := fs.String("owner", "", "owner name")
	file := fs.String("credential-file", "", "private credential file")
	resume := fs.Bool("resume", false, "retry with existing prepared credential")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || *owner == "" {
		return errors.New("project name and owner are required")
	}
	c, err := preparedFile(*file, "", *resume)
	if err != nil {
		return err
	}
	var backend interface {
		CreatePreparedProject(context.Context, string, string, string, coord.Credential) (coord.Project, error)
	}
	if *socket != "" {
		backend, err = coord.NewLocalRemote(*socket)
	} else {
		var store *coord.Store
		store, err = coord.Open(*db)
		if err == nil {
			defer store.Close()
			backend = store
		}
	}
	if err != nil {
		return fmt.Errorf("credential retained at %s; retry with --resume: %w", *file, err)
	}
	p, err := backend.CreatePreparedProject(context.Background(), c.ProjectID, *name, *owner, coord.Credential{PrincipalID: c.PrincipalID, Token: c.Token})
	if err != nil {
		return fmt.Errorf("credential retained at %s; retry with --resume and the same names: %w", *file, err)
	}
	fmt.Printf("Created project %s; credential saved to %s\n", p.ID, *file)
	return nil
}
func runCoordAdd(args []string) error {
	fs := flag.NewFlagSet("coord-add", flag.ContinueOnError)
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	socket := fs.String("socket", "", "private local coordination daemon socket")
	remoteURL := fs.String("remote", "", "HTTPS home endpoint")
	tlsCA := fs.String("tls-ca", "", "trusted home server CA certificate")
	tlsCert := fs.String("tls-cert", "", "enrolled client certificate")
	tlsKey := fs.String("tls-key", "", "client private key")
	tlsServerName := fs.String("tls-server-name", "", "optional server certificate name")
	ownerFile := fs.String("owner-credential", "", "owner credential file")
	name := fs.String("name", "", "principal name")
	role := fs.String("role", "worker", "owner, worker, or reviewer")
	clientCertificate := fs.String("client-certificate", "", "optional remote client certificate to grant this project")
	accessExpiresIn := fs.Duration("access-expires-in", 0, "optional lifetime for the certificate project grant (for example 24h)")
	file := fs.String("credential-file", "", "private credential file")
	resume := fs.Bool("resume", false, "retry with existing prepared credential")
	if err := fs.Parse(args); err != nil {
		return err
	}
	owner, err := readCoordCredential(*ownerFile)
	if err != nil {
		return err
	}
	c, err := preparedFile(*file, owner.ProjectID, *resume)
	if err != nil {
		return err
	}
	var backend interface {
		AddPreparedPrincipal(context.Context, string, string, string, string, coord.Credential) (coord.Credential, error)
		AddPreparedRemotePrincipal(context.Context, string, string, string, string, coord.Credential, string, int64) (coord.Credential, error)
	}
	if *socket != "" {
		if *remoteURL != "" {
			return errors.New("choose either --socket or --remote")
		}
		backend, err = coord.NewLocalRemote(*socket)
	} else if *remoteURL != "" {
		backend, err = coord.NewRemote(*remoteURL, *tlsCA, *tlsCert, *tlsKey, *tlsServerName)
	} else {
		var store *coord.Store
		store, err = coord.Open(*db)
		if err == nil {
			defer store.Close()
			backend = store
		}
	}
	if err != nil {
		return fmt.Errorf("credential retained at %s; retry with --resume: %w", *file, err)
	}
	prepared := coord.Credential{PrincipalID: c.PrincipalID, Token: c.Token}
	if *clientCertificate != "" {
		if *accessExpiresIn < 0 {
			return errors.New("access expiry must not be negative")
		}
		fingerprint, fpErr := certificateFingerprint(*clientCertificate)
		if fpErr != nil {
			return fpErr
		}
		_, err = backend.AddPreparedRemotePrincipal(context.Background(), owner.ProjectID, owner.Token, *name, *role, prepared, fingerprint, expiryTimestamp(*accessExpiresIn))
	} else {
		_, err = backend.AddPreparedPrincipal(context.Background(), owner.ProjectID, owner.Token, *name, *role, prepared)
	}
	if err != nil {
		return fmt.Errorf("credential retained at %s; retry with --resume and the same name and role: %w", *file, err)
	}
	fmt.Printf("Created principal %s; credential saved to %s\n", c.PrincipalID, *file)
	return nil
}
func runCoordMCP(args []string) error {
	fs := flag.NewFlagSet("coord-mcp", flag.ContinueOnError)
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	file := fs.String("credential-file", "", "project credential file")
	profile := fs.String("profile", "default", "local Gossip identity profile in registry mode")
	remote := fs.String("remote", "", "HTTPS origin for a mutually authenticated home node")
	socket := fs.String("socket", "", "private local coordination daemon socket")
	ca := fs.String("tls-ca", "", "trusted server CA certificate")
	cert := fs.String("tls-cert", "", "client certificate")
	key := fs.String("tls-key", "", "client private key")
	serverName := fs.String("tls-server-name", "", "optional server certificate name")
	outboxPath := fs.String("outbox", "", "private local SQLite queue for remote messages (defaults to a per-credential path)")
	hostCapabilities := fs.String("host-capabilities", "", "comma-separated configured host reports: notification,wake,launch,interrupt,isolated_workspace,usage_reporting,model_selection")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var hostCapabilityNames []string
	for _, name := range strings.Split(*hostCapabilities, ",") {
		if strings.TrimSpace(name) != "" {
			hostCapabilityNames = append(hostCapabilityNames, strings.TrimSpace(name))
		}
	}
	if _, err := coord.HostReportedCapabilities(hostCapabilityNames); err != nil {
		return err
	}
	if *file == "" && *remote == "" && *socket == "" {
		return runRegistryCoordMCP(*db, *profile, hostCapabilityNames)
	}
	c, err := readCoordCredential(*file)
	if err != nil {
		return err
	}
	if *remote != "" && *socket != "" {
		return errors.New("choose either remote or socket")
	}
	if *socket != "" {
		if *outboxPath != "" {
			return errors.New("outbox requires a remote home")
		}
		backend, err := coord.NewLocalRemote(*socket)
		if err != nil {
			return err
		}
		adapter, err := coord.NewMCPAdapterWithHostCapabilities(backend, c.ProjectID, c.Token, nil, hostCapabilityNames)
		if err != nil {
			return err
		}
		defer adapter.Close()
		return server.ServeStdio(adapter.Server)
	}
	if *remote != "" {
		backend, err := coord.NewRemote(*remote, *ca, *cert, *key, *serverName)
		if err != nil {
			return err
		}
		if *outboxPath == "" {
			*outboxPath = coordDefaultOutboxPath(c)
		}
		var adapter *coord.MCPAdapter
		outbox, err := coord.OpenOutbox(*outboxPath, *remote, c.ProjectID, c.PrincipalID, c.Token, backend)
		if err != nil {
			return err
		}
		adapter, err = coord.NewMCPAdapterWithHostCapabilities(backend, c.ProjectID, c.Token, outbox, hostCapabilityNames)
		if err != nil {
			outbox.Close()
			return err
		}
		defer adapter.Close()
		return server.ServeStdio(adapter.Server)
	}
	if *outboxPath != "" {
		return errors.New("outbox requires a remote home")
	}
	s, err := coord.Open(*db)
	if err != nil {
		return err
	}
	defer s.Close()
	adapter, err := coord.NewMCPAdapterWithHostCapabilities(s, c.ProjectID, c.Token, nil, hostCapabilityNames)
	if err != nil {
		return err
	}
	defer adapter.Close()
	return server.ServeStdio(adapter.Server)
}

// coord-connection imports legacy project credentials into the per-device
// registry. Source credential files are intentionally left in place.
func runCoordConnection(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: gossip coord-connection add|list|remove")
	}
	action := args[0]
	fs := flag.NewFlagSet("coord-connection "+action, flag.ContinueOnError)
	dbPath := fs.String("db", coordDefaultDB(), "local coordination database")
	credentialFile := fs.String("credential-file", "", "existing private project credential to import")
	profile := fs.String("profile", "default", "local identity profile")
	name := fs.String("name", "", "display name")
	homeID := fs.String("home-id", "", "stable coordinator identity (required for remote connections)")
	endpoint := fs.String("endpoint", "", "HTTPS mTLS home endpoint; blank uses the local coordinator")
	ca := fs.String("tls-ca", "", "trusted home CA certificate path")
	cert := fs.String("tls-cert", "", "client certificate path")
	key := fs.String("tls-key", "", "client private key path")
	checkout := fs.String("checkout", "", "optional local checkout mapping")
	projectID := fs.String("project-id", "", "project ID for remove")
	principalID := fs.String("principal-id", "", "principal ID for remove")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	registryDir, err := coord.DefaultGossipConfigDir()
	if err != nil {
		return err
	}
	registry, err := coord.OpenDeviceRegistry(registryDir)
	if err != nil {
		return err
	}
	defer registry.Close()
	ctx := context.Background()
	switch action {
	case "list":
		connections, err := registry.List(ctx)
		if err != nil {
			return err
		}
		for _, c := range connections {
			fmt.Printf("%s\t%s\t%s\t%s\t%s\n", c.Profile, c.Name, c.ProjectID, c.PrincipalID, c.Endpoint)
		}
		return nil
	case "remove":
		if *homeID == "" || *projectID == "" || *principalID == "" {
			return errors.New("remove requires --home-id, --project-id, and --principal-id")
		}
		if *profile == "" {
			*profile = "default"
		}
		return registry.Remove(ctx, *profile, *homeID, *projectID, *principalID)
	case "add":
		if *credentialFile == "" {
			return errors.New("add requires --credential-file")
		}
		credential, err := readCoordCredential(*credentialFile)
		if err != nil {
			return err
		}
		var backend coord.Backend
		if *endpoint == "" {
			local, err := coord.Open(*dbPath)
			if err != nil {
				return err
			}
			defer local.Close()
			backend = local
			if *homeID == "" {
				*homeID = local.InstanceID()
			}
		} else {
			if *homeID == "" {
				return errors.New("remote import requires --home-id from the trusted home invitation")
			}
			if *ca == "" || *cert == "" || *key == "" {
				return errors.New("remote import requires --tls-ca, --tls-cert, and --tls-key")
			}
			remote, err := coord.NewRemote(*endpoint, *ca, *cert, *key, "")
			if err != nil {
				return err
			}
			backend = remote
		}
		valid, err := backend.CredentialValid(ctx, credential.ProjectID, credential.Token)
		if err != nil {
			return fmt.Errorf("verify project connection: %w", err)
		}
		if !valid {
			return errors.New("project credential was rejected; connection was not saved")
		}
		frame, err := backend.SyncProject(ctx, credential.ProjectID, credential.Token, 0, 1)
		if err != nil {
			return fmt.Errorf("verify project-scoped read: %w", err)
		}
		if frame.HomeInstanceID == "" {
			return errors.New("home did not report a stable identity; connection was not saved")
		}
		if *homeID != "" && *homeID != frame.HomeInstanceID {
			return errors.New("trusted home identity does not match the connected coordinator")
		}
		*homeID = frame.HomeInstanceID
		if *name == "" {
			*name = credential.ProjectID
		}
		if *profile == "" {
			*profile = "default"
		}
		c := coord.DeviceConnection{Profile: *profile, HomeID: *homeID, ProjectID: credential.ProjectID, PrincipalID: credential.PrincipalID, Name: *name, Endpoint: *endpoint, CAFile: *ca, CertFile: *cert, KeyFile: *key, Checkout: *checkout}
		if err = registry.Put(ctx, c, credential.Token); err != nil {
			return err
		}
		fmt.Printf("Imported %s as profile %s after a project-scoped read. The source credential file remains unchanged.\n", *name, *profile)
		return nil
	default:
		return errors.New("usage: gossip coord-connection add|list|remove")
	}
}

func runRegistryCoordMCP(dbPath, defaultProfile string, hostCapabilities []string) error {
	registryDir, err := coord.DefaultGossipConfigDir()
	if err != nil {
		return err
	}
	registry, err := coord.OpenDeviceRegistry(registryDir)
	if err != nil {
		return fmt.Errorf("open local Gossip registry: %w", err)
	}
	defer registry.Close()
	connections, err := registry.List(context.Background())
	if err != nil {
		return err
	}
	local, err := coord.Open(dbPath)
	if err != nil {
		return err
	}
	defer local.Close()
	if len(connections) == 0 {
		localProjects, lerr := local.ListLocalDashboardProjects(context.Background())
		if lerr != nil || len(localProjects) == 0 {
			return errors.New("no project connections or local projects are configured; add one in the Gossip dashboard or import with `gossip coord-connection add`")
		}
	}
	type registryBackend interface {
		coord.Backend
		WhoAmI(context.Context, string, string) (coord.Principal, error)
	}
	type cachedAdapter struct {
		adapter    *coord.MCPAdapter
		backend    registryBackend
		connection coord.DeviceConnection
		token      string
	}
	var mu sync.Mutex
	cache := map[string]cachedAdapter{}
	closeAdapter := func(v cachedAdapter) {
		v.adapter.Close()
		if r, ok := v.backend.(interface{ CloseIdleConnections() }); ok {
			r.CloseIdleConnections()
		}
	}
	closeAll := func() {
		mu.Lock()
		defer mu.Unlock()
		for _, v := range cache {
			closeAdapter(v)
		}
	}
	defer closeAll()
	keyFor := func(c coord.DeviceConnection) string {
		return c.Profile + "\x00" + c.HomeID + "\x00" + c.ProjectID + "\x00" + c.PrincipalID
	}
	open := func(ctx context.Context, c coord.DeviceConnection, token string) (cachedAdapter, error) {
		key := keyFor(c)
		mu.Lock()
		defer mu.Unlock()
		if a, ok := cache[key]; ok {
			if a.connection == c && a.token == token {
				return a, nil
			}
			delete(cache, key)
			closeAdapter(a)
		}
		var backend registryBackend
		if c.Endpoint == "" {
			backend = local
		} else {
			remote, err := registry.DialRemote(ctx, c)
			if err != nil {
				return cachedAdapter{}, fmt.Errorf("connect to %s: %w", c.Name, err)
			}
			backend = remote
			defer func() {
				if _, ok := cache[key]; !ok {
					remote.CloseIdleConnections()
				}
			}()
		}
		actor, e := backend.WhoAmI(ctx, c.ProjectID, token)
		if e != nil {
			return cachedAdapter{}, fmt.Errorf("verify project-scoped read for %q: %w", c.Name, e)
		}
		if actor.ID != c.PrincipalID {
			return cachedAdapter{}, fmt.Errorf("stored credential identifies a different principal for %q: %w", c.Name, coord.ErrUnauthorized)
		}
		homeID := actor.HomeInstanceID
		if homeID == "" {
			// Older coordinators only return their instance ID in project sync.
			frame, err := backend.SyncProject(ctx, c.ProjectID, token, 0, 1)
			if err != nil {
				return cachedAdapter{}, fmt.Errorf("verify home for %q: %w", c.Name, err)
			}
			homeID = frame.HomeInstanceID
		}
		if homeID != c.HomeID {
			return cachedAdapter{}, fmt.Errorf("trusted home identity changed for %q; remove or re-pair the connection", c.Name)
		}
		var box *coord.Outbox
		if c.Endpoint != "" {
			box, e = coord.OpenOutbox(coordDefaultOutboxPath(coordCredential{ProjectID: c.ProjectID, PrincipalID: c.PrincipalID, Token: token}), c.Endpoint, c.ProjectID, c.PrincipalID, token, backend)
			if e != nil {
				return cachedAdapter{}, e
			}
		}
		adapter, e := coord.NewMCPAdapterWithHostCapabilities(backend, c.ProjectID, token, box, hostCapabilities)
		if e != nil {
			if box != nil {
				box.Close()
			}
			return cachedAdapter{}, e
		}
		v := cachedAdapter{adapter: adapter, backend: backend, connection: c, token: token}
		cache[key] = v
		return v, nil
	}
	registerPresence := func(ctx context.Context, adapter *coord.MCPAdapter) {
		// The stdio session exposes client metadata for both initialize-based and
		// request-scoped MCP versions.
		if session, ok := server.ClientSessionFromContext(ctx).(server.SessionWithClientInfo); ok && session.Initialized() {
			client := session.GetClientInfo()
			adapter.RegisterPresence(coord.MCPClientInfo{Name: client.Name, Version: client.Version})
		}
	}
	resolve := func(ctx context.Context, profile, project, checkout string) (*server.MCPServer, error) {
		c, token, e := registry.Resolve(ctx, profile, project, checkout)
		if e != nil {
			return nil, e
		}
		v, e := open(ctx, c, token)
		if e != nil {
			return nil, e
		}
		registerPresence(ctx, v.adapter)
		return v.adapter.Server, nil
	}
	projects := func(ctx context.Context) (any, error) {
		return listRegistryProjectsSnapshot(ctx, registry, local, defaultProfile, func(c coord.DeviceConnection, token string) error {
			_, oe := open(ctx, c, token)
			return oe
		})
	}
	joinLocal := func(ctx context.Context, profile, project, agentName, permissionNote string, userPermission bool) (any, error) {
		return joinLocalRegistryProject(ctx, registry, local, defaultProfile, profile, project, agentName, permissionNote, userPermission)
	}
	inbox := func(ctx context.Context, profile, project, checkout, dismiss string) (any, error) {
		c, token, err := registry.Resolve(ctx, profile, project, checkout)
		if err != nil {
			return nil, err
		}
		adapter, err := open(ctx, c, token)
		if err != nil {
			return nil, err
		}
		actor, err := adapter.backend.WhoAmI(ctx, c.ProjectID, token)
		if err != nil {
			return nil, err
		}
		if actor.ID != c.PrincipalID {
			return nil, coord.ErrUnauthorized
		}
		registerPresence(ctx, adapter.adapter)
		return registry.ServiceInbox(ctx, c, dismiss)
	}
	srv := coord.RegistryMCPServerWithOptions(coord.RegistryMCPOptions{
		DefaultProfile: defaultProfile,
		Projects:       projects,
		Resolve:        resolve,
		Inbox:          inbox,
		JoinLocal:      joinLocal,
	})
	coord.AddFileReservationTool(srv, defaultProfile, func(ctx context.Context, profile, project, checkout, op, handle string, paths []string) ([]coord.FileReservation, error) {
		c, token, err := registry.Resolve(ctx, profile, project, checkout)
		if err != nil {
			return nil, err
		}
		if err := verifyFileIdentity(ctx, dbPath, c, token); err != nil {
			return nil, err
		}
		return registry.FileReservations(ctx, c, op, handle, paths)
	})
	return server.ServeStdio(srv)
}

func profileAllowsLocalDiscovery(connections []coord.DeviceConnection, profile string) bool {
	if strings.TrimSpace(profile) == "" {
		profile = "default"
	}
	hasLocal := false
	hasRemote := false
	for _, c := range connections {
		if c.Profile != profile {
			continue
		}
		if c.Endpoint != "" {
			hasRemote = true
		} else {
			hasLocal = true
		}
	}
	// If a profile is explicitly configured for remote LAN/FRP access and has no
	// local endpoints, keep it strictly confined to its explicit remote grant(s).
	if hasRemote && !hasLocal {
		return false
	}
	return true
}

func listRegistryProjectsSnapshot(ctx context.Context, registry *coord.DeviceRegistry, local *coord.Store, defaultProfile string, probe func(coord.DeviceConnection, string) error) (any, error) {
	items, err := registry.List(ctx)
	if err != nil {
		return nil, err
	}
	type connectionStatus struct {
		coord.DeviceConnection
		Scope string            `json:"scope"`
		State string            `json:"state"`
		Inbox coord.InboxStatus `json:"inbox"`
	}
	connections := make([]connectionStatus, 0, len(items))
	joinedByProject := map[string][]string{}
	joinedInDefault := map[string]bool{}
	for _, c := range items {
		token, te := registry.Token(c)
		state := "unavailable"
		if te == nil && probe(c, token) == nil {
			state = "ready"
		}
		scope := "local"
		if c.Endpoint != "" {
			scope = "remote_lan_or_frp"
		}
		c.SecretID = ""
		entry := connectionStatus{DeviceConnection: c, Scope: scope, State: state}
		if state == "ready" {
			entry.Inbox, err = registry.InboxStatus(ctx, c)
			if err != nil {
				return nil, err
			}
		}
		connections = append(connections, entry)
		joinedByProject[c.ProjectID] = append(joinedByProject[c.ProjectID], c.Profile)
		if c.Profile == defaultProfile && c.Endpoint == "" {
			joinedInDefault[c.ProjectID] = true
		}
	}

	type localProjectChoice struct {
		ProjectID            string   `json:"project_id"`
		Name                 string   `json:"name"`
		Scope                string   `json:"scope"`
		Status               string   `json:"status"`
		PlanRevision         int      `json:"plan_revision"`
		JoinedProfiles       []string `json:"joined_profiles,omitempty"`
		JoinRequiresApproval bool     `json:"join_requires_user_permission"`
	}
	localAllowed := profileAllowsLocalDiscovery(items, defaultProfile)
	var localAvailable []localProjectChoice
	if localAllowed && local != nil {
		localProjects, lerr := local.ListLocalDashboardProjects(ctx)
		if lerr == nil {
			for _, lp := range localProjects {
				if joinedInDefault[lp.ProjectID] {
					continue
				}
				localAvailable = append(localAvailable, localProjectChoice{
					ProjectID:            lp.ProjectID,
					Name:                 lp.ProjectName,
					Scope:                "local",
					Status:               lp.Status,
					PlanRevision:         lp.PlanRevision,
					JoinedProfiles:       joinedByProject[lp.ProjectID],
					JoinRequiresApproval: true,
				})
			}
		}
	}
	return map[string]any{
		"default_profile":         defaultProfile,
		"local_discovery_allowed": localAllowed,
		"connections":             connections,
		"local_available":         localAvailable,
		"note":                    "Only local projects on this machine can be listed in local_available or joined via operation=join after explicit user confirmation. LAN and FRP peers stay pinned to explicitly granted remote projects.",
	}, nil
}

func matchLocalProjectBySelector(projects []coord.LocalProjectStatus, selector string) (coord.LocalProjectStatus, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return coord.LocalProjectStatus{}, errors.New("project ID or name is required")
	}
	for _, p := range projects {
		if p.ProjectID == selector {
			return p, nil
		}
	}
	var exact []coord.LocalProjectStatus
	var fold []coord.LocalProjectStatus
	for _, p := range projects {
		if p.ProjectName == selector {
			exact = append(exact, p)
		} else if strings.EqualFold(p.ProjectName, selector) {
			fold = append(fold, p)
		}
	}
	candidates := exact
	if len(candidates) == 0 {
		candidates = fold
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	if len(candidates) > 1 {
		return coord.LocalProjectStatus{}, fmt.Errorf("local project name %q is ambiguous; specify the project_id", selector)
	}
	return coord.LocalProjectStatus{}, fmt.Errorf("local project %q was not found on this machine; LAN/FRP projects cannot be self-joined without explicit owner pairing", selector)
}

func joinLocalRegistryProject(ctx context.Context, registry *coord.DeviceRegistry, local *coord.Store, defaultProfile, profile, projectSelector, agentName, permissionNote string, userPermission bool) (any, error) {
	if !userPermission {
		return nil, errors.New("explicit user permission is required before joining a local project; ask the user for confirmation and retry with user_permission=true")
	}
	targetProfile := strings.TrimSpace(profile)
	if targetProfile == "" {
		targetProfile = defaultProfile
	}
	if targetProfile == "" {
		targetProfile = "default"
	}
	items, err := registry.List(ctx)
	if err != nil {
		return nil, err
	}
	if !profileAllowsLocalDiscovery(items, targetProfile) {
		return nil, errors.New("only local profiles can list or join local projects; LAN and FRP profiles stay restricted to explicitly paired remote projects")
	}
	if local == nil {
		return nil, errors.New("local project store is unavailable")
	}
	trimmed := strings.TrimSpace(projectSelector)
	for _, c := range items {
		if c.Endpoint != "" && (c.ProjectID == trimmed || strings.EqualFold(c.Name, trimmed)) {
			localProjects, _ := local.ListLocalDashboardProjects(ctx)
			foundLocal := false
			for _, lp := range localProjects {
				if lp.ProjectID == c.ProjectID {
					foundLocal = true
					break
				}
			}
			if !foundLocal {
				return nil, errors.New("only local projects on this machine can be joined after explicit user permission; LAN and FRP projects require explicit owner pairing or a project credential")
			}
		}
	}
	localProjects, err := local.ListLocalDashboardProjects(ctx)
	if err != nil {
		return nil, err
	}
	matched, err := matchLocalProjectBySelector(localProjects, projectSelector)
	if err != nil {
		return nil, err
	}
	homeID := local.InstanceID()
	for _, c := range items {
		if c.Profile == targetProfile && c.HomeID == homeID && c.ProjectID == matched.ProjectID && c.Endpoint == "" {
			if tok, tokErr := registry.Token(c); tokErr == nil {
				if valid, vErr := local.CredentialValid(ctx, c.ProjectID, tok); vErr == nil && valid {
					return map[string]any{
						"status":       "already_joined",
						"scope":        "local",
						"profile":      c.Profile,
						"home_id":      c.HomeID,
						"project_id":   c.ProjectID,
						"name":         c.Name,
						"principal_id": c.PrincipalID,
					}, nil
				}
			}
		}
	}
	workerName := strings.TrimSpace(agentName)
	if workerName == "" {
		workerName = targetProfile
	}
	cred, err := local.EnrollLocalWorker(ctx, matched.ProjectID, workerName, permissionNote)
	if err != nil {
		return nil, fmt.Errorf("join local project %q: %w", matched.ProjectName, err)
	}
	conn := coord.DeviceConnection{
		Profile:     targetProfile,
		HomeID:      homeID,
		ProjectID:   matched.ProjectID,
		PrincipalID: cred.PrincipalID,
		Name:        matched.ProjectName,
	}
	if err := registry.Put(ctx, conn, cred.Token); err != nil {
		return nil, err
	}
	return map[string]any{
		"status":       "joined",
		"scope":        "local",
		"profile":      targetProfile,
		"home_id":      homeID,
		"project_id":   matched.ProjectID,
		"name":         matched.ProjectName,
		"principal_id": cred.PrincipalID,
		"role":         "worker",
		"agent_name":   workerName,
	}, nil
}

func runCoordBootstrapKey(args []string) error {
	fs := flag.NewFlagSet("coord-bootstrap-key", flag.ContinueOnError)
	file := fs.String("key-file", "", "private create-only project bootstrap API key file")
	db := fs.String("db", "", "local coordination database to authorize this key for project creation")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("--key-file is required")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return err
	}
	output, err := os.OpenFile(*file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := output.WriteString(base64.RawURLEncoding.EncodeToString(key) + "\n")
	syncErr := output.Sync()
	closeErr := output.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(*file)
		return errors.New("could not save bootstrap API key securely")
	}
	if *db != "" {
		store, openErr := coord.Open(*db)
		if openErr == nil {
			openErr = store.ConfigureLocalBootstrapKey(context.Background(), base64.RawURLEncoding.EncodeToString(key))
			closeErr = store.Close()
		}
		if openErr != nil || closeErr != nil {
			_ = os.Remove(*file)
			if openErr != nil {
				return fmt.Errorf("configure local bootstrap key: %w", openErr)
			}
			return fmt.Errorf("close coordination database after key setup: %w", closeErr)
		}
	}
	fmt.Printf("Create-only bootstrap API key saved to %s\n", *file)
	return nil
}

func runCoordMCPBootstrap(args []string) error {
	fs := flag.NewFlagSet("coord-mcp-bootstrap", flag.ContinueOnError)
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	socket := fs.String("socket", "", "private local coordination daemon socket")
	remoteURL := fs.String("remote", "", "HTTPS project home for remote bootstrap")
	tlsCA := fs.String("tls-ca", "", "trusted home server CA certificate (required with --remote)")
	tlsCert := fs.String("tls-cert", "", "client certificate issued by the home CA")
	tlsKey := fs.String("tls-key", "", "client private key")
	tlsServerName := fs.String("tls-server-name", "", "optional server certificate name")
	keyFile := fs.String("bootstrap-api-key-file", "", "private create-only bootstrap API key configured for this MCP server")
	credentialDir := fs.String("credential-dir", filepath.Join(filepath.Dir(coordDefaultDB()), "credentials"), "directory for private project owner credentials")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyFile == "" {
		return errors.New("--bootstrap-api-key-file is required; create one with gossip coord-bootstrap-key")
	}
	if *remoteURL != "" && *socket != "" {
		return errors.New("choose either --remote or --socket")
	}
	info, err := os.Lstat(*keyFile)
	if err != nil {
		return err
	}
	if err = validatePrivateCredentialInfo(info); err != nil {
		return fmt.Errorf("bootstrap API key: %w", err)
	}
	key, err := os.ReadFile(*keyFile)
	if err != nil {
		return err
	}
	apiKey := strings.TrimSpace(string(key))
	if len(apiKey) < 32 {
		return errors.New("bootstrap API key must contain at least 32 characters")
	}
	var creator interface {
		CreatePreparedProjectWithWorkspaceUsingBootstrapKey(context.Context, string, string, string, string, string, string, coord.GitObservation, coord.Credential) (coord.Project, coord.Credential, coord.Repository, coord.Workspace, error)
	}
	var store *coord.Store
	if *remoteURL != "" {
		creator, err = coord.NewRemoteBootstrap(*remoteURL, *tlsCA, *tlsCert, *tlsKey, *tlsServerName, apiKey)
	} else if *socket != "" {
		creator, err = coord.NewLocalRemote(*socket)
	} else {
		store, err = coord.Open(*db)
		creator = store
	}
	if err != nil {
		return err
	}
	if store != nil {
		defer store.Close()
	}
	return server.ServeStdio(coord.ProjectBootstrapMCPServer(creator, *credentialDir, apiKey))
}

func runCoordAccess(args []string) error {
	fs := flag.NewFlagSet("coord-access", flag.ContinueOnError)
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	socket := fs.String("socket", "", "private local coordination daemon socket")
	remoteURL := fs.String("remote", "", "HTTPS home endpoint")
	tlsCA := fs.String("tls-ca", "", "trusted home server CA certificate")
	tlsCert := fs.String("tls-cert", "", "enrolled client certificate")
	tlsKey := fs.String("tls-key", "", "client private key")
	tlsServerName := fs.String("tls-server-name", "", "optional server certificate name")
	credentialFile := fs.String("credential-file", "", "owner credential for the project")
	action := fs.String("action", "list", "list, grant, or revoke")
	fingerprint := fs.String("fingerprint", "", "client certificate SHA-256 fingerprint")
	certificate := fs.String("certificate", "", "client certificate PEM; fingerprint is calculated locally")
	expiresIn := fs.Duration("expires-in", 0, "optional grant lifetime, for example 24h; zero is indefinite")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := readCoordCredential(*credentialFile)
	if err != nil {
		return err
	}
	if *fingerprint != "" && *certificate != "" {
		return errors.New("provide either --fingerprint or --certificate")
	}
	fp := *fingerprint
	if *certificate != "" {
		fp, err = certificateFingerprint(*certificate)
		if err != nil {
			return err
		}
	}
	if *action != "list" && *action != "grant" && *action != "revoke" {
		return errors.New("action must be list, grant, or revoke")
	}
	if *action != "list" && fp == "" {
		return errors.New("grant and revoke require --fingerprint or --certificate")
	}
	if *expiresIn < 0 || (*action != "grant" && *expiresIn != 0) {
		return errors.New("--expires-in must be nonnegative and applies only to grant")
	}
	var backend interface {
		AddCertificateGrantUntil(context.Context, string, string, string, int64) (coord.CertificateGrant, error)
		ListCertificateGrants(context.Context, string, string) ([]coord.CertificateGrant, error)
		RevokeCertificateGrant(context.Context, string, string, string) error
	}
	if *socket != "" {
		if *remoteURL != "" {
			return errors.New("choose either --socket or --remote")
		}
		backend, err = coord.NewLocalRemote(*socket)
		if err != nil {
			return err
		}
	} else if *remoteURL != "" {
		backend, err = coord.NewRemote(*remoteURL, *tlsCA, *tlsCert, *tlsKey, *tlsServerName)
		if err != nil {
			return err
		}
	} else {
		backend, err = coord.Open(*db)
		if err != nil {
			return err
		}
		defer backend.(*coord.Store).Close()
	}
	ctx := context.Background()
	switch *action {
	case "list":
		grants, e := backend.ListCertificateGrants(ctx, c.ProjectID, c.Token)
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(grants)
	case "grant":
		var expiresAt int64
		if *expiresIn > 0 {
			expiresAt = time.Now().Add(*expiresIn).UnixMilli()
		}
		grant, e := backend.AddCertificateGrantUntil(ctx, c.ProjectID, c.Token, fp, expiresAt)
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(grant)
	case "revoke":
		if err = backend.RevokeCertificateGrant(ctx, c.ProjectID, c.Token, fp); err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, "Client certificate access revoked")
		return nil
	}
	return nil
}

func runCoordServe(args []string) error {
	fs := flag.NewFlagSet("coord-serve", flag.ContinueOnError)
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	listen := fs.String("listen", net.JoinHostPort("127.0.0.1", strconv.Itoa(coord.DefaultPeerListenPort)), "TLS listening address")
	certFile := fs.String("tls-cert", "", "server certificate")
	keyFile := fs.String("tls-key", "", "server private key")
	clientCA := fs.String("client-ca", "", "trusted client CA certificate")
	clientCAKey := fs.String("client-ca-key", "", "private client CA key enabling invitation enrollment")
	bootstrapKeyFile := fs.String("bootstrap-api-key-file", "", "optional private create-only API key for remote project creation")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		return err
	}
	caBytes, err := os.ReadFile(*clientCA)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		return errors.New("invalid client CA certificate")
	}
	s, err := coord.Open(*db)
	if err != nil {
		return err
	}
	defer s.Close()
	config := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
	var handler http.Handler
	if *bootstrapKeyFile == "" {
		handler = coord.RPCHandlerWithCertificateGrants(s)
	} else {
		bootstrapInfo, statErr := os.Lstat(*bootstrapKeyFile)
		if statErr != nil {
			return statErr
		}
		if err = validatePrivateCredentialInfo(bootstrapInfo); err != nil {
			return fmt.Errorf("bootstrap API key: %w", err)
		}
		bootstrapBytes, readErr := os.ReadFile(*bootstrapKeyFile)
		if readErr != nil {
			return readErr
		}
		handler, err = coord.RPCHandlerWithBootstrapKey(s, strings.TrimSpace(string(bootstrapBytes)))
		if err != nil {
			return err
		}
	}
	if *clientCAKey != "" {
		info, err := os.Lstat(*clientCAKey)
		if err != nil {
			return err
		}
		if err = validatePrivateCredentialInfo(info); err != nil {
			return fmt.Errorf("client CA key: %w", err)
		}
		signingPair, err := tls.LoadX509KeyPair(*clientCA, *clientCAKey)
		if err != nil {
			return err
		}
		if len(signingPair.Certificate) != 1 {
			return errors.New("enrollment requires one client CA certificate")
		}
		ca, err := x509.ParseCertificate(signingPair.Certificate[0])
		if err != nil {
			return err
		}
		signer, ok := signingPair.PrivateKey.(crypto.Signer)
		if !ok || !ca.IsCA || ca.KeyUsage&x509.KeyUsageCertSign == 0 {
			return errors.New("enrollment requires a certificate-signing CA")
		}
		config.ClientAuth = tls.VerifyClientCertIfGiven
		handler = coord.EnrollmentHandler(s, handler, ca, signer)
	}
	listener, err := tls.Listen("tcp", *listen, config)
	if err != nil {
		return err
	}
	defer listener.Close()
	fmt.Fprintf(os.Stderr, "Coordination TLS endpoint: %s\n", listener.Addr())
	web := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	go func() {
		<-sigCtx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = web.Shutdown(shutCtx)
	}()
	err = web.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func runCoordFRP(args []string) error {
	fs := flag.NewFlagSet("coord-frp", flag.ContinueOnError)
	server := fs.String("server", "", "FRP server host or IP")
	serverPort := fs.Int("server-port", 7000, "FRP control port")
	token := fs.String("token", "", "FRP server authentication token")
	localPort := fs.Int("local-port", coord.DefaultPeerListenPort, "local mutual-TLS coordination port")
	remotePort := fs.Int("remote-port", 0, "public FRP TCP port assigned to this home node")
	configFile := fs.String("config-file", "", "private destination path for generated FRP config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *server == "" || strings.ContainsAny(*server, "/\\ \t\r\n") || *token == "" || len(*token) > 4096 || *remotePort < 1 || *remotePort > 65535 || *localPort < 1 || *localPort > 65535 || *serverPort < 1 || *serverPort > 65535 || *configFile == "" {
		return errors.New("server, token, valid server/local/remote ports, and --config-file are required")
	}
	cfg := tunnel.FRPClientConfig{ServerAddr: *server, ServerPort: *serverPort, AuthToken: *token, ProxyName: "gossip-coordination", ProxyType: "tcp", LocalIP: "127.0.0.1", LocalPort: *localPort, RemotePort: *remotePort, UseEncryption: true, UseCompression: true}
	data := []byte(tunnel.GenerateFRPCTOML(cfg))
	f, err := os.OpenFile(*configFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(*configFile)
		}
	}()
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		dir, openErr := os.Open(filepath.Dir(*configFile))
		if openErr != nil {
			return openErr
		}
		err = dir.Sync()
		closeErr := dir.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	cleanup = false
	fmt.Printf("Private FRP TCP config written to %s; it forwards to the mutual-TLS coordination listener on %s:%d\n", *configFile, cfg.LocalIP, cfg.LocalPort)
	return nil
}

func runCoordUI(args []string) error {
	fs := flag.NewFlagSet("coord-ui", flag.ContinueOnError)
	serviceCheck := fs.Bool("service-capability", false, "report installer service capability")
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	port := fs.Int("port", coord.DefaultDashboardPort, "dashboard port (or GOSSIP_DASHBOARD_PORT)")
	listen := fs.String("listen", "127.0.0.1", "dashboard listen address")
	socket := fs.String("socket", "", "private local coordination daemon socket")
	profile := fs.String("profile", "default", "local Gossip agent profile for this dashboard")
	tlsCert := fs.String("tls-cert", "", "HTTPS server certificate (required off loopback)")
	tlsKey := fs.String("tls-key", "", "HTTPS server private key")
	clientCA := fs.String("client-ca", "", "trusted human client CA for mutual TLS")
	var hosts stringListFlag
	fs.Var(&hosts, "host", "allowed HTTPS Host including port; repeat for each dashboard URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *serviceCheck {
		fmt.Println("gossip-inbox-v1")
		return nil
	}
	portExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			portExplicit = true
		}
	})
	selectedPort := *port
	if !portExplicit {
		if envPort := strings.TrimSpace(os.Getenv("GOSSIP_DASHBOARD_PORT")); envPort != "" {
			parsed, convErr := strconv.Atoi(envPort)
			if convErr != nil || parsed < 1 || parsed > 65535 {
				return errors.New("invalid GOSSIP_DASHBOARD_PORT")
			}
			selectedPort = parsed
		} else if *socket == "" {
			selectedPort = coord.LoadSavedDashboardPort(filepath.Dir(*db))
		}
	}
	if selectedPort < 0 || selectedPort > 65535 {
		return errors.New("invalid dashboard port")
	}
	ip := net.ParseIP(*listen)
	loopback := strings.EqualFold(*listen, "localhost") || (ip != nil && ip.IsLoopback())
	if !loopback {
		return errors.New("coord-ui serves a local browser dashboard only; use coord-serve for authenticated LAN or FRP peer RPC")
	}
	if *tlsCert != "" || *tlsKey != "" || *clientCA != "" || len(hosts) != 0 {
		return errors.New("HTTPS dashboard mode is disabled; open the loopback dashboard and pair remote peers through Gossip")
	}
	var backend coord.WebBackend
	if *socket != "" {
		remote, err := coord.NewLocalRemote(*socket)
		if err != nil {
			return err
		}
		backend = remote
	} else {
		store, err := coord.Open(*db)
		if err != nil {
			return err
		}
		defer store.Close()
		backend = store
	}
	address := net.JoinHostPort(*listen, strconv.Itoa(selectedPort))
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	var srvMu sync.Mutex
	activeListener := listener
	activeAddr := listener.Addr().String()
	var activeSrv *http.Server
	closing := false
	fatalErrCh := make(chan error, 1)
	defer func() {
		srvMu.Lock()
		ln := activeListener
		activeListener = nil
		srvMu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
	}()
	fmt.Fprintf(os.Stderr, "Coordination dashboard: http://%s\n", activeAddr)

	var handler http.Handler = coord.NewWebHandler(backend)
	var topHandler http.Handler = handler
	if *socket == "" {
		registry, regErr := coord.OpenDeviceRegistry("")
		if regErr != nil {
			return fmt.Errorf("open local Gossip device registry: %w", regErr)
		}
		defer registry.Close()
		homeID := ""
		if local, ok := backend.(interface{ InstanceID() string }); ok {
			homeID = local.InstanceID()
		}
		localStore := backend.(*coord.Store)
		wh := coord.NewWebHandlerWithRegistry(backend, registry, *profile, homeID)
		peerMgr, peerErr := coord.NewPeerRuntime(localStore, filepath.Dir(*db))
		if peerErr != nil {
			return fmt.Errorf("initialize local peer runtime: %w", peerErr)
		}
		defer func() { _ = peerMgr.Close() }()
		if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
			peerMgr.SetDashboardPort(tcpAddr.Port)
		}
		if startErr := peerMgr.StartIfEnabled(context.Background()); startErr != nil {
			fmt.Fprintf(os.Stderr, "Peer access restore warning: %v\n", startErr)
		}
		wh.SetPeerRuntime(peerMgr)
		dashboard := wh
		topHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			srvMu.Lock()
			curAddr := activeAddr
			srvMu.Unlock()
			if r.Method == http.MethodGet && r.URL.Path == "/healthz" && r.Host == curAddr {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Gossip-Service-Pid", strconv.Itoa(os.Getpid()))
				fmt.Fprint(w, "gossip-inbox-v1")
				return
			}
			dashboard.ServeHTTP(w, r)
		})
		peerMgr.SetDashboardPortChanger(func(newPort int) (string, error) {
			newAddr := net.JoinHostPort(*listen, strconv.Itoa(newPort))
			newLn, bindErr := net.Listen("tcp", newAddr)
			if bindErr != nil {
				return "", fmt.Errorf("bind dashboard port %d: %w", newPort, bindErr)
			}
			srvMu.Lock()
			if closing {
				srvMu.Unlock()
				_ = newLn.Close()
				return "", errors.New("dashboard is shutting down")
			}
			oldSrv := activeSrv
			newSrv := &http.Server{Handler: topHandler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
			activeListener = newLn
			activeAddr = newLn.Addr().String()
			activeSrv = newSrv
			boundURL := "http://" + activeAddr
			srvMu.Unlock()

			fmt.Fprintf(os.Stderr, "Coordination dashboard switched to: %s\n", boundURL)
			go func() {
				serveErr := newSrv.Serve(newLn)
				if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
					srvMu.Lock()
					isCurrent := activeSrv == newSrv && !closing
					srvMu.Unlock()
					if isCurrent {
						select {
						case fatalErrCh <- serveErr:
						default:
						}
					}
				}
			}()
			if oldSrv != nil {
				time.AfterFunc(350*time.Millisecond, func() {
					shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_ = oldSrv.Shutdown(shutCtx)
				})
			}
			return boundURL, nil
		})
		pollCtx, stopPoll := context.WithCancel(context.Background())
		pollDone := make(chan struct{})
		go func() {
			defer close(pollDone)
			registry.RunInboxWorker(pollCtx, localStore)
		}()
		defer func() { stopPoll(); <-pollDone }()
	}
	web := &http.Server{Handler: topHandler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	srvMu.Lock()
	activeSrv = web
	srvMu.Unlock()

	go func() {
		serveErr := web.Serve(listener)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			srvMu.Lock()
			isCurrent := activeSrv == web && !closing
			srvMu.Unlock()
			if isCurrent {
				select {
				case fatalErrCh <- serveErr:
				default:
				}
			}
		}
	}()

	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()
	select {
	case <-sigCtx.Done():
		srvMu.Lock()
		closing = true
		curSrv := activeSrv
		srvMu.Unlock()
		if curSrv != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = curSrv.Shutdown(shutCtx)
		}
		return nil
	case fatalErr := <-fatalErrCh:
		return fatalErr
	}
}

func runCoordRemote(args []string) error {
	fs := flag.NewFlagSet("coord-remote", flag.ContinueOnError)
	action := fs.String("action", "status", "status, enable, or disable")
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	socket := fs.String("socket", "", "private local coordination daemon socket")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *action != "status" && *action != "enable" && *action != "disable" {
		return errors.New("--action must be status, enable, or disable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var enabled bool
	if *socket != "" {
		remote, err := coord.NewLocalRemote(*socket)
		if err != nil {
			return err
		}
		defer remote.CloseIdleConnections()
		if *action == "status" {
			enabled, err = remote.LocalRemoteAccessStatus(ctx)
		} else {
			enabled = *action == "enable"
			err = remote.LocalSetRemoteAccessEnabled(ctx, enabled)
		}
		if err != nil {
			return err
		}
	} else {
		store, err := coord.Open(*db)
		if err != nil {
			return err
		}
		defer store.Close()
		if *action == "status" {
			enabled, err = store.RemoteAccessEnabled(ctx)
		} else {
			enabled = *action == "enable"
			err = store.SetRemoteAccessEnabled(ctx, enabled)
		}
		if err != nil {
			return err
		}
	}
	if enabled {
		fmt.Println("Remote coordination enabled")
	} else {
		fmt.Println("Remote coordination disabled (local kill switch active)")
	}
	return nil
}

func runCoordDaemon(args []string) error {
	fs := flag.NewFlagSet("coord-daemon", flag.ContinueOnError)
	db := fs.String("db", coordDefaultDB(), "local coordination database")
	socket := fs.String("socket", filepath.Join(filepath.Dir(coordDefaultDB()), "coord.sock"), "private Unix socket path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := coord.Open(*db)
	if err != nil {
		return err
	}
	defer s.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return coord.ServeLocal(ctx, s, *socket)
}

func runCoordMigrate(args []string) error {
	fs := flag.NewFlagSet("coord-migrate", flag.ContinueOnError)
	legacyDir := fs.String("legacy-dir", "", "legacy .local/gossip directory to inspect")
	dryRun := fs.Bool("dry-run", false, "inspect and report without changing data (the default)")
	apply := fs.Bool("apply", false, "import legacy records into a project-scoped historical archive")
	db := fs.String("db", coordDefaultDB(), "local coordination database for --apply")
	credentialFile := fs.String("credential-file", "", "private owner credential file for --apply")
	acceptWarnings := fs.Bool("accept-warnings", false, "proceed after reviewing all preflight warnings")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *legacyDir == "" {
		return errors.New("--legacy-dir is required")
	}
	if *dryRun && *apply {
		return errors.New("choose either --dry-run or --apply")
	}
	if !*apply {
		if *acceptWarnings {
			return errors.New("--accept-warnings applies only with --apply")
		}
		report, err := coord.AuditLegacyStore(*legacyDir)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	}
	if *credentialFile == "" {
		return errors.New("--credential-file is required with --apply")
	}
	source, err := filepath.Abs(*legacyDir)
	if err != nil {
		return err
	}
	database, err := filepath.Abs(*db)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(source, database)
	if err != nil {
		return err
	}
	if relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
		return errors.New("coordination database must be outside the legacy source directory")
	}
	credential, err := preparedFile(*credentialFile, "", true)
	if err != nil {
		return err
	}
	store, err := coord.Open(database)
	if err != nil {
		return err
	}
	defer store.Close()
	imported, audit, err := store.ImportLegacyArchive(context.Background(), credential.ProjectID, credential.Token, source, *acceptWarnings)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Import coord.LegacyImport   `json:"import"`
		Audit  coord.MigrationAudit `json:"audit"`
	}{Import: imported, Audit: audit})
}

func runCoordOpenAPI(args []string) error {
	fs := flag.NewFlagSet("openapi", flag.ContinueOnError)
	toolFilter := fs.String("tool", "", "Optional MCP tool name filter (e.g. gossip_send, gossip_sync)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(coord.BuildOpenAPISpec(*toolFilter))
}

type stringListFlag []string

func (v *stringListFlag) String() string         { return strings.Join(*v, ",") }
func (v *stringListFlag) Set(value string) error { *v = append(*v, value); return nil }
