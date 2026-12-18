package cli

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/buildinfo"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/module"
)

type healthResponse struct {
	Status    string `json:"status"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	GoVersion string `json:"go_version"`
	DB        struct {
		Status        string `json:"status"`
		JournalMode   string `json:"journal_mode"`
		ForeignKeys   bool   `json:"foreign_keys"`
		Synchronous   int    `json:"synchronous"`
		SchemaVersion int    `json:"schema_version"`
	} `json:"db"`
	Lock struct {
		Held   bool   `json:"held"`
		Status string `json:"status"`
	} `json:"lock"`
}

type capabilitiesResponse struct {
	Version      string                       `json:"version"`
	Modules      []module.ModuleMeta          `json:"modules"`
	Capabilities []module.Capability          `json:"capabilities"`
	Accounts     []accounts.CapabilitySummary `json:"accounts"`
	Auth         struct {
		Kind    string   `json:"kind"`
		Scopes  []string `json:"scopes"`
		IsAdmin bool     `json:"is_admin"`
	} `json:"auth"`
	DownloadStorage download.StorageStatus `json:"download_storage"`
}

type statusOutput struct {
	Health       healthResponse       `json:"health"`
	Capabilities capabilitiesResponse `json:"capabilities"`
}

func (r *runner) runVersion(args []string) error {
	fs := r.newFlagSet("version")
	if err := r.parseSubcommandFlags(fs, args, versionHelpText()); err != nil {
		return err
	}
	info := buildinfo.Current()
	if r.globals.JSON {
		return writeJSON(r.io.Stdout, info)
	}
	_, err := fmt.Fprintln(r.io.Stdout, info.String())
	return err
}

func (r *runner) runStatus(ctx context.Context, args []string) error {
	fs := r.newFlagSet("status")
	if err := r.parseSubcommandFlags(fs, args, statusHelpText()); err != nil {
		return err
	}

	client, err := r.newClient()
	if err != nil {
		return err
	}

	var out statusOutput
	if _, err := client.DoJSONWithAllowedStatuses(
		ctx, http.MethodGet, "/api/v1/health", nil, nil, &out.Health, http.StatusServiceUnavailable,
	); err != nil {
		return err
	}
	if _, err := client.DoJSON(ctx, http.MethodGet, "/api/v1/capabilities", nil, nil, &out.Capabilities); err != nil {
		return err
	}

	if r.globals.JSON {
		return writeJSON(r.io.Stdout, out)
	}

	scopesStr := "-"
	if len(out.Capabilities.Auth.Scopes) > 0 {
		scopesStr = strings.Join(out.Capabilities.Auth.Scopes, ", ")
	}
	dl := out.Capabilities.DownloadStorage
	dlDesc := fmt.Sprintf(
		"configured=%s enabled=%s isolated=%s mount=%s",
		formatBool(dl.Configured),
		formatBool(dl.Enabled),
		formatBool(dl.Isolated),
		fallbackDash(dl.MountStatus),
	)
	if strings.TrimSpace(dl.Reason) != "" {
		dlDesc += " (" + dl.Reason + ")"
	}

	printKV(r.io.Stdout, [][2]string{
		{"Service Status", fallbackDash(out.Health.Status)},
		{"Version", fmt.Sprintf("%s (commit=%s, go=%s)", fallbackDash(out.Health.Version), fallbackDash(out.Health.Commit), fallbackDash(out.Health.GoVersion))},
		{"Database", fmt.Sprintf("status=%s journal=%s schema_version=%d foreign_keys=%s",
			fallbackDash(out.Health.DB.Status),
			fallbackDash(out.Health.DB.JournalMode),
			out.Health.DB.SchemaVersion,
			formatBool(out.Health.DB.ForeignKeys),
		)},
		{"Process Lock", fmt.Sprintf("status=%s held=%s", fallbackDash(out.Health.Lock.Status), formatBool(out.Health.Lock.Held))},
		{"Auth Principal", fmt.Sprintf("kind=%s scopes=[%s] admin=%s",
			fallbackDash(out.Capabilities.Auth.Kind),
			scopesStr,
			formatBool(out.Capabilities.Auth.IsAdmin),
		)},
		{"Download Storage", dlDesc},
		{"Accounts", strconv.Itoa(len(out.Capabilities.Accounts))},
	})

	if len(out.Capabilities.Modules) > 0 {
		_, _ = fmt.Fprintln(r.io.Stdout)
		tw := newTabWriter(r.io.Stdout)
		_, _ = fmt.Fprintln(tw, "MODULE\tNAME\tVERSION\tENABLED\tCAPABILITIES")
		for _, m := range out.Capabilities.Modules {
			caps := make([]string, 0, len(m.ProvidedCapabilities))
			for _, c := range m.ProvidedCapabilities {
				caps = append(caps, string(c))
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				m.ID,
				fallbackDash(m.Name),
				fallbackDash(m.Version),
				formatBool(m.Enabled),
				fallbackDash(strings.Join(caps, ",")),
			)
		}
		_ = tw.Flush()
	}
	return nil
}
