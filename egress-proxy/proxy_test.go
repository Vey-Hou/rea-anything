package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func echoServer(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
			}()
		}
	}()
	return listener.Addr().String()
}

func startProxy(t *testing.T, allowPrivate bool, targets ...string) string {
	t.Helper()
	proxy, err := NewProxy(targets, allowPrivate, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func readStatus(reader *bufio.Reader) (int, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return 0, err
	}
	var status int
	if _, err := fmt.Sscanf(line, "HTTP/1.1 %d", &status); err != nil {
		return 0, err
	}
	for {
		header, err := reader.ReadString('\n')
		if err != nil {
			return 0, err
		}
		if header == "\r\n" {
			return status, nil
		}
	}
}

func connect(t *testing.T, proxyAddr, target string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	status, err := readStatus(reader)
	if err != nil {
		t.Fatal(err)
	}
	return conn, reader, status
}

func TestAllowedDestinationIsTunnelled(t *testing.T) {
	target := echoServer(t)
	conn, reader, status := connect(t, startProxy(t, true, target), target)
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatal(err)
	}
	line, err := reader.ReadString('\n')
	if err != nil || line != "ping\n" {
		t.Fatalf("%q %v", line, err)
	}
}

func TestOtherDestinationsAreRefused(t *testing.T) {
	allowed := echoServer(t)
	other := echoServer(t)
	proxyAddr := startProxy(t, true, allowed)
	host, port, err := net.SplitHostPort(allowed)
	if err != nil {
		t.Fatal(err)
	}
	denied := []string{other, "example.com:443", net.JoinHostPort(host, "1"), net.JoinHostPort("localhost", port), "deepseek.ai.evil.example:443"}
	for _, target := range denied {
		if _, _, status := connect(t, proxyAddr, target); status != http.StatusForbidden {
			t.Errorf("%s: status %d", target, status)
		}
	}
}

func TestHostMatchingIgnoresCase(t *testing.T) {
	proxy, err := NewProxy([]string{"API.DeepSeek.COM:443"}, false, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	if !proxy.permitted("api.deepseek.com:443") || proxy.permitted("deepseek.ai:80") || proxy.permitted("deepseek.ai") {
		t.Fatal("host matching is wrong")
	}
}

func TestPrivateAddressesAreRefusedUnlessAllowed(t *testing.T) {
	target := echoServer(t)
	if _, _, status := connect(t, startProxy(t, false, target), target); status != http.StatusBadGateway {
		t.Fatalf("loopback destination reached through a production proxy: %d", status)
	}
	for _, address := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.16.0.1", "169.254.169.254", "::1", "fd00::1", "0.0.0.0"} {
		if public(net.ParseIP(address)) {
			t.Errorf("%s treated as public", address)
		}
	}
	for _, address := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !public(net.ParseIP(address)) {
			t.Errorf("%s treated as private", address)
		}
	}
}

func TestPlainRequestsAreRejected(t *testing.T) {
	proxyAddr := startProxy(t, true, "example.com:443")
	resp, err := http.Get("http://" + proxyAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestAllowlistValidation(t *testing.T) {
	for _, targets := range [][]string{nil, {"deepseek.ai"}, {":443"}, {"deepseek.ai:"}} {
		if _, err := NewProxy(targets, false, log.New(io.Discard, "", 0)); err == nil {
			t.Errorf("accepted %v", targets)
		}
	}
}
