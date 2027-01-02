//go:build linux

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"
)

const agentUID = 9999 // Android AID_NOBODY
const inetGID = 3003   // Android AID_INET
const pairSocket = "@abolt.pair"

func randomHex(size int) (string, error) {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil { return "", err }
	return hex.EncodeToString(b), nil
}

func main() {
	if err := run(os.Args[1:]); err != nil { log.Fatal(err) }
}

func run(args []string) error {
	if os.Geteuid() != 0 { return errors.New("start the agent and local management from the KernelSU module") }
	switch {
	case len(args) == 2 && args[0] == "web-token":
		return webTokenCLI(args[1])
	case len(args) == 2 && args[0] == "bridge-key":
		key, err := randomHex(32)
		if err != nil { return err }
		return writePrivate(args[1], []byte(key))
	case len(args) == 1:
		switch args[0] {
		case "unpair", "mcp-token", "mcp-revoke", "mcp-status", "mcp-cert":
			return localClient(args[0])
		}
		return errors.New("unknown local command")
	case len(args) == 3 && args[0] == "serve":
		return serve(args[1], args[2])
	default:
		return errors.New("usage: abolt-agent serve CONFIG_DIR BRIDGE_KEY | bridge-key FILE | unpair | web-token set|generate|status|off | mcp-token | mcp-revoke | mcp-status | mcp-cert")
	}
}

func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".abolt-*")
	if err != nil { return err }
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil { tmp.Close(); return err }
	if err := tmp.Close(); err != nil { return err }
	return os.Rename(tmp.Name(), path)
}

func readListen(dir string) (net.IP, error) {
	b, err := os.ReadFile(filepath.Join(dir, "listen"))
	if errors.Is(err, os.ErrNotExist) { return net.IPv4(127, 0, 0, 1), nil }
	if err != nil { return nil, err }
	ip := net.ParseIP(strings.TrimSpace(string(b)))
	if ip == nil || ip.To4() == nil || (!ip.IsPrivate() && !ip.IsLoopback()) {
		return nil, errors.New("listen must contain one RFC1918 or loopback IPv4 address assigned to the phone")
	}
	return ip, nil
}

func readPublicOrigin(dir string) (origin string, host string, err error) {
	data, err := os.ReadFile(filepath.Join(dir, "public-origin"))
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return "", "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") ||
		strings.HasSuffix(u.Host, ":") {
		return "", "", errors.New("public-origin must be an HTTPS origin without credentials, path, query or fragment")
	}
	if port := u.Port(); port != "" {
		_, _, splitErr := net.SplitHostPort(u.Host)
		n, err := strconv.Atoi(port)
		if splitErr != nil || err != nil || n < 1 || n > 65535 {
			return "", "", errors.New("public-origin port must be in 1..65535")
		}
	}
	host = strings.ToLower(u.Host)
	return "https://" + host, host, nil
}

func readCertificate(dir string, ip net.IP) (tls.Certificate, string, error) {
	path := filepath.Join(dir, "web-tls.pem")
	pair, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) { return tls.Certificate{}, "", err }
	load := func(data []byte) (tls.Certificate, string, error) {
		cert, err := tls.X509KeyPair(data, data)
		if err != nil { return cert, "", err }
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil { return cert, "", err }
		if leaf.VerifyHostname(ip.String()) != nil || time.Until(leaf.NotAfter) < 24*time.Hour || time.Now().Before(leaf.NotBefore) {
			return cert, "", errors.New("certificate no longer matches the address or is near expiration")
		}
		return cert, fmt.Sprintf("%x", sha256.Sum256(cert.Certificate[0])), nil
	}
	if err == nil {
		if cert, fingerprint, err := load(pair); err == nil { return cert, fingerprint, nil }
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil { return tls.Certificate{}, "", err }
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil { return tls.Certificate{}, "", err }
	if serial.Sign() == 0 { serial.SetInt64(1) }
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "abolt " + ip.String()},
		NotBefore: now.Add(-5*time.Minute), NotAfter: now.AddDate(1, 0, 0), IPAddresses: []net.IP{ip},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil { return tls.Certificate{}, "", err }
	priv, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil { return tls.Certificate{}, "", err }
	pair = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv})...)
	if err := writePrivate(path, pair); err != nil { return tls.Certificate{}, "", err }
	return load(pair)
}

func dropPrivileges() error {
	if err := syscall.Setgroups([]int{inetGID}); err != nil { return err }
	if err := syscall.Setgid(agentUID); err != nil { return err }
	if err := syscall.Setuid(agentUID); err != nil { return err }
	// PR_SET_NO_NEW_PRIVS applies per thread. The Android build uses pure Go Linux syscalls.
	if _, _, e := syscall.AllThreadsSyscall6(syscall.SYS_PRCTL, 38, 1, 0, 0, 0, 0); e != 0 { return e }
	if os.Getuid() != agentUID || os.Geteuid() != agentUID || os.Getgid() != agentUID || os.Getegid() != agentUID {
		return errors.New("could not drop agent privileges")
	}
	return nil
}

func applyAndroidTimezone() {
	if os.Getenv("TZ") != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/system/bin/getprop", "persist.sys.timezone").Output()
	if err != nil {
		return
	}
	tz := strings.TrimSpace(string(out))
	if tz == "" {
		return
	}
	if loc, err := time.LoadLocation(tz); err == nil {
		time.Local = loc
	}
}

func serve(dir, keyFile string) error {
	applyAndroidTimezone()
	if err := os.MkdirAll(dir, 0700); err != nil { return err }
	ip, err := readListen(dir)
	if err != nil { return err }
	publicOrigin, publicHost, err := readPublicOrigin(dir)
	if err != nil { return err }
	key, err := os.ReadFile(keyFile)
	if err != nil { return err }
	if len(key) != 64 { return errors.New("invalid bridge capability") }
	cert, fingerprint, err := readCertificate(dir, ip)
	if err != nil { return err }
	// Open only the fixed state files before dropping root. The network
	// process has no directory access and cannot choose a path to write.
	screens, err := openWorkspace(dir)
	if err != nil { return err }
	defer screens.close()
	web, err := openWebLogin(dir)
	if err != nil { return err }
	defer web.file.Close()
	scripts, err := openScriptStore(dir)
	if err != nil { return err }
	defer scripts.close()
	if err := dropPrivileges(); err != nil { return fmt.Errorf("drop network agent privileges: %w", err) }
	address := net.JoinHostPort(ip.String(), "8443")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer cancel()
	s, err := newConsole(ctx, bridge{key: key}, ip, address, fingerprint)
	if err != nil { return err }
	s.screens = screens
	s.scripts = scripts
	s.web = web
	s.publicOrigin, s.publicHost = publicOrigin, publicHost
	s.publicCert = pem.EncodeToMemory(&pem.Block{Type:"CERTIFICATE", Bytes:cert.Certificate[0]})
	ln, err := net.Listen("tcp4", address)
	if err != nil { return err }
	defer ln.Close()
	local, err := net.ListenUnix("unix", &net.UnixAddr{Name: pairSocket, Net: "unix"})
	if err != nil { return err }
	defer local.Close()
	go s.localCommands(local)
	go s.expireStreams(ctx)
	go s.runScheduler(ctx)
	server := &http.Server{
		Handler: s.routes(), TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
		ReadHeaderTimeout: 4*time.Second, ReadTimeout: 8*time.Second, WriteTimeout: 75*time.Second,
		IdleTimeout: 35*time.Second, MaxHeaderBytes: 16<<10,
	}
	go func() { <-ctx.Done(); _ = server.Close(); _ = local.Close(); s.close() }()
	log.Printf("0.5.3-p5.3 listening at https://%s", address)
	if publicOrigin != "" { log.Printf("0.5.3-p5.3 trusted public origin: %s", publicOrigin) }
	err = server.ServeTLS(ln, "", "")
	s.close()
	if errors.Is(err, http.ErrServerClosed) { return nil }
	return err
}
