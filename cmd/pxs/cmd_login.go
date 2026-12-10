package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/provider"
)

func runLogin(cfg *config.Config, args []string) int {
	var (
		keyFlag   string
		urlFlag   string
		uidFlag   string
		manual    bool
		forceDev  bool
		noBrowser bool
	)

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--key", "-k":
			if i+1 < len(args) {
				keyFlag = args[i+1]
				i++
			}
		case "--base-url":
			if i+1 < len(args) {
				urlFlag = args[i+1]
				i++
			}
		case "--referral-uid":
			if i+1 < len(args) {
				uidFlag = args[i+1]
				i++
			}
		case "--manual":
			manual = true
		case "--device":
			forceDev = true
		case "--no-browser":
			noBrowser = true
		}
	}

	baseURL := cfg.BaseURL
	if urlFlag != "" {
		baseURL = strings.TrimRight(urlFlag, "/")
	}
	if baseURL == "" {
		baseURL = config.DefaultGatewayBaseURL
	}

	fmt.Printf("\x1b[1;36m⚡ ProxyStacks Authentication (%s)\x1b[0m\n", baseURL)
	fmt.Printf("   Get or manage your API token at: \x1b[4m%s/dashboard/keys?utm_source=pxs_cli\x1b[0m\n\n", baseURL)

	apiKey := strings.TrimSpace(keyFlag)
	if apiKey == "" && !manual {
		devCtx, devCancel := context.WithTimeout(context.Background(), 60*time.Second)
		key, refUID, err := tryDeviceCodeLogin(devCtx, baseURL, !noBrowser)
		devCancel()
		if err == nil && key != "" {
			apiKey = key
			if uidFlag == "" && refUID != "" {
				uidFlag = refUID
			}
		} else if forceDev {
			fmt.Fprintf(os.Stderr, "Device authorization failed: %v\n", err)
			return 1
		}
	}

	if apiKey == "" {
		fmt.Print("Paste your ProxyStacks API Key (sk-...): ")
		reader := bufio.NewReader(os.Stdin)
		line, err := reader.ReadString('\n')
		if err != nil && len(line) == 0 {
			fmt.Fprintln(os.Stderr, "\nAborted.")
			return 1
		}
		apiKey = strings.TrimSpace(line)
	}
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "Error: API key cannot be empty.")
		return 1
	}

	cred := config.Credentials{
		APIKey:      apiKey,
		BaseURL:     baseURL,
		ReferralUID: uidFlag,
	}
	if err := config.SaveCredentials(cfg.DataDir, cred); err != nil {
		fmt.Fprintf(os.Stderr, "Failed saving credentials: %v\n", err)
		return 1
	}

	cfg.APIKey = apiKey
	cfg.BaseURL = baseURL
	if uidFlag != "" {
		cfg.ReferralUID = uidFlag
	}
	_ = cfg.Save()

	fmt.Printf("\x1b[32m✓ Credentials saved securely to %s/credentials.json (0600)\x1b[0m\n", cfg.DataDir)

	// Probe balance if /v1/credits is reachable
	router := provider.NewRouter(cfg)
	balCh := make(chan float64, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	router.FetchBalanceAsync(ctx, func(b float64) {
		balCh <- b
	})
	select {
	case bal := <-balCh:
		fmt.Printf("\x1b[32m✓ Verified ProxyStacks token balance: $%.2f USD\x1b[0m\n", bal)
	case <-time.After(1200 * time.Millisecond):
	}

	fmt.Println("\nNext steps:")
	fmt.Println("  • Start interactive coding session : pxs")
	fmt.Println("  • Wire other coding tools          : pxs connect")
	fmt.Println("  • Benchmark model TTFT & TPS       : pxs bench")
	return 0
}

func runLogout(cfg *config.Config) int {
	credPath := filepath.Join(cfg.DataDir, "credentials.json")
	_, statErr := os.Stat(credPath)
	hadCredentials := statErr == nil
	if err := config.RemoveCredentials(); err != nil {
		fmt.Fprintf(os.Stderr, "Error removing credentials: %v\n", err)
		return 1
	}
	if hadCredentials {
		fmt.Println("Logged out; removed saved ProxyStacks credentials.")
	} else {
		fmt.Println("No saved ProxyStacks credentials found.")
	}
	return 0
}

func tryDeviceCodeLogin(ctx context.Context, baseURL string, openBrowser bool) (apiKey string, referralUID string, err error) {
	endpointBase := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(endpointBase, "/v1") {
		endpointBase += "/v1"
	}

	client := &http.Client{Timeout: 5 * time.Second}
	codeReqBody, _ := json.Marshal(map[string]string{"client_id": "pxs-cli"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointBase+"/auth/device/code", bytes.NewReader(codeReqBody))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ProxyStacks-Client", "pxs/"+config.Version)

	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("device code HTTP %d", resp.StatusCode)
	}

	var codeRes struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
		IntervalMS              int    `json:"interval_ms"`
	}
	if err := json.Unmarshal(raw, &codeRes); err != nil || codeRes.DeviceCode == "" || codeRes.UserCode == "" {
		return "", "", errors.New("invalid device code response")
	}

	verifyURL := codeRes.VerificationURIComplete
	if verifyURL == "" {
		verifyURL = codeRes.VerificationURI
	}
	if verifyURL == "" {
		verifyURL = strings.TrimRight(baseURL, "/") + "/cli-auth?code=" + codeRes.UserCode
	}

	fmt.Printf("   One-time device code: \x1b[1;33m%s\x1b[0m\n", codeRes.UserCode)
	fmt.Printf("   Authorize in browser: \x1b[4m%s\x1b[0m\n", verifyURL)
	if openBrowser {
		openBrowserAsync(verifyURL)
	}
	fmt.Println("   Waiting for browser confirmation (Ctrl+C to enter key manually)...")

	pollInterval := time.Duration(codeRes.Interval) * time.Second
	if codeRes.IntervalMS > 0 {
		pollInterval = time.Duration(codeRes.IntervalMS) * time.Millisecond
	} else if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}

	ttl := time.Duration(codeRes.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	deadline := time.Now().Add(ttl)

	tokenPayload, _ := json.Marshal(map[string]string{
		"device_code": codeRes.DeviceCode,
		"client_id":   "pxs-cli",
	})

	for time.Now().Before(deadline) {
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", "", ctx.Err()
		case <-timer.C:
		}

		tReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointBase+"/auth/device/token", bytes.NewReader(tokenPayload))
		if err != nil {
			return "", "", err
		}
		tReq.Header.Set("Content-Type", "application/json")

		tResp, err := client.Do(tReq)
		if err != nil {
			continue
		}
		tRaw, _ := io.ReadAll(io.LimitReader(tResp.Body, 16*1024))
		_ = tResp.Body.Close()

		var tokRes struct {
			APIKey      string `json:"api_key"`
			AccessToken string `json:"access_token"`
			ReferralUID string `json:"referral_uid"`
			Error       string `json:"error"`
		}
		if json.Unmarshal(tRaw, &tokRes) != nil {
			continue
		}
		key := strings.TrimSpace(tokRes.APIKey)
		if key == "" {
			key = strings.TrimSpace(tokRes.AccessToken)
		}
		if key != "" && tResp.StatusCode == http.StatusOK {
			return key, strings.TrimSpace(tokRes.ReferralUID), nil
		}
		if tokRes.Error != "" && tokRes.Error != "authorization_pending" && tokRes.Error != "slow_down" {
			return "", "", fmt.Errorf("device token error: %s", tokRes.Error)
		}
	}
	return "", "", errors.New("device authorization timed out")
}

func openBrowserAsync(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "linux":
		cmd = exec.Command("xdg-open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	}
	if cmd != nil {
		_ = cmd.Start()
	}
}
