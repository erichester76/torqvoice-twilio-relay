package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	base := strings.TrimRight(env("RELAY_URL", "http://127.0.0.1:8080"), "/")
	token := os.Getenv("ADMIN_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "ADMIN_TOKEN is required")
		os.Exit(1)
	}
	client := &http.Client{Timeout: 15 * time.Second}

	switch os.Args[1] {
	case "stats":
		do(client, http.MethodGet, base+"/admin/stats", token)
	case "list":
		path := "/admin/items"
		if len(os.Args) > 2 {
			path += "?status=" + os.Args[2]
		}
		do(client, http.MethodGet, base+path, token)
	case "retry":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: relayctl retry <id>")
			os.Exit(2)
		}
		do(client, http.MethodPost, base+"/admin/items/"+os.Args[2]+"/retry", token)
	case "purge":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: relayctl purge <id>")
			os.Exit(2)
		}
		do(client, http.MethodPost, base+"/admin/items/"+os.Args[2]+"/purge", token)
	default:
		usage()
		os.Exit(2)
	}
}

func do(client *http.Client, method, url, token string) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
		os.Exit(1)
	}
	var pretty any
	if json.Unmarshal(body, &pretty) == nil {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(pretty)
		return
	}
	os.Stdout.Write(body)
}

func usage() {
	fmt.Fprintf(os.Stderr, `relayctl — admin client for the Twilio webhook relay

Environment:
  RELAY_URL     default http://127.0.0.1:8080
  ADMIN_TOKEN   required

Commands:
  relayctl stats
  relayctl list [status]
  relayctl retry <id>
  relayctl purge <id>
`)
}

func env(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
