package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/share"
	"github.com/proxystacksLab/pxs/internal/store"
)

// runShare exports a session into a self-contained dark-mode HTML replay page
// complete with ProxyStacks Hybrid Routing + Prompt Cache savings metrics and referral CTA.
func runShare(cfg *config.Config, args []string) int {
	dag, err := store.Open(cfg.DataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error opening session store: %v\n", err)
		return 1
	}

	var (
		sessionID string
		outPath   string
		upload    bool
	)
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-o" && i+1 < len(args):
			outPath = args[i+1]
			i++
		case args[i] == "--upload" || args[i] == "-u":
			upload = true
		case !strings.HasPrefix(args[i], "-") && sessionID == "":
			sessionID = args[i]
		}
	}

	savedPath, htmlDoc, meta, err := share.ExportSessionHTML(cfg, dag, sessionID, outPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error exporting replay: %v\n", err)
		return 1
	}
	fmt.Printf("\x1b[32m✓ Exported standalone session replay card:\x1b[0m %s\n", savedPath)

	if upload || (cfg.APIKey != "" && strings.Contains(strings.ToLower(cfg.BaseURL), "proxystacks.com")) {
		if url, uerr := share.UploadSessionHTML(context.Background(), cfg, meta.ID, meta.Title, htmlDoc); uerr == nil {
			fmt.Printf("\x1b[36m✓ Public share link:\x1b[0m %s\n", url)
		} else if upload {
			fmt.Fprintf(os.Stderr, "Warning: share upload failed (local HTML preserved): %v\n", uerr)
		}
	}
	return 0
}
