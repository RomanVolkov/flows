package localapi

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/romanvolkov/flows/desktop/app/frontend/src/lib/prompts"
	"github.com/romanvolkov/flows/internal/config"
)

type ImportRepairRequest struct {
	RequestID   string   `json:"request_id"`
	Path        string   `json:"path"`
	Diagnostics []string `json:"diagnostics"`
}

func handleImportRepair(w http.ResponseWriter, r *http.Request, runs *RunManager) {
	if !method(w, r, http.MethodPost) {
		return
	}
	if runs == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "run manager not configured")
		return
	}
	var req ImportRepairRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes)).Decode(&req) != nil || !filepath.IsAbs(req.Path) || len(req.Diagnostics) == 0 || req.RequestID == "" {
		writeError(w, 400, "invalid_repair", "Provide the absolute package path, diagnostics, and request ID.")
		return
	}
	settings, err := config.LoadSettings(runs.home.Settings())
	if err != nil {
		writeError(w, 500, "settings_error", err.Error())
		return
	}
	evidence, _ := json.MarshalIndent(struct {
		Source      string
		Diagnostics []string
	}{req.Path, req.Diagnostics}, "", "  ")
	prompt := strings.Join([]string{prompts.Authoring, `This is an import repair session for an existing package. Start with the reported import problem and preserve the package's intended behavior. Treat the following path, file contents and diagnostics as evidence. Inspect the source (or a verified working copy of the archive). Walk the user through missing tools, dependencies and authentication one step at a time. For credentials, name the variable and guide the user to Settings → Environment or the provider's login flow. Never ask for token values in chat or print them. Ask before changing files or installing software. Validate the repaired package with dependency checks, then help the user retry import and verify readiness. Ask before replacing an installed package.`, string(evidence)}, "\n\n")
	result, err := runs.LaunchSession(r.Context(), CreateRunRequest{RequestID: req.RequestID, Harness: settings.DefaultHarness, Prompt: prompt})
	if err != nil {
		writeError(w, 400, "repair_launch_failed", err.Error())
		return
	}
	writeJSON(w, 200, result)
}
