package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Providers is `ciproxy providers [--probe ID] [--set-used ID=MIN] [--wake ID] [--sleep ID] [--disable ID] [--enable ID] [--remove ID] [--json]`:
// health, quota and overage of every provider; --probe asks one provider now;
// --set-used corrects the minutes the ledger holds for the current period;
// --disable / --enable pauses or resumes routing new jobs to a provider without
// removing it; --remove deletes a dynamically registered worker provider.
// --json prints an array of provider objects: all of them, or the ones the
// flags acted on.
func Providers(args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("providers", flag.ContinueOnError)
	set.SetOutput(stderr)
	probe := set.String("probe", "", "probe provider `ID` now and show what it reports")
	setUsed := set.String("set-used", "", "set the used minutes of provider ID's current period, as `ID=MIN`")
	wake := set.String("wake", "", "wake power-managed worker provider `ID`")
	sleep := set.String("sleep", "", "sleep power-managed worker provider `ID`")
	disable := set.String("disable", "", "disable routing new jobs to provider `ID` (keeps worker service and running jobs intact)")
	enable := set.String("enable", "", "re-enable routing new jobs to provider `ID`")
	remove := set.String("remove", "", "remove dynamic worker provider `ID`")
	asJSON := set.Bool("json", false, "print JSON")
	pos, code, ok := parseFlags(set, args)
	if !ok {
		return code
	}
	if len(pos) > 0 {
		return fail(stderr, "providers", usagef("unexpected arguments"))
	}
	if *disable != "" && *disable == *enable {
		return fail(stderr, "providers", usagef("cannot both --disable and --enable %s", *disable))
	}
	var usedID string
	var usedMin float64
	if *setUsed != "" {
		id, val, found := strings.Cut(*setUsed, "=")
		m, err := strconv.ParseFloat(val, 64)
		if !found || id == "" || err != nil || m < 0 {
			return fail(stderr, "providers", usagef("--set-used wants ID=MIN with MIN a number of minutes, 0 or more"))
		}
		usedID, usedMin = id, m
	}
	c, err := loadClient()
	if err != nil {
		return fail(stderr, "providers", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *remove != "" {
		if err := c.removeProvider(ctx, *remove); err != nil {
			return fail(stderr, "providers", err)
		}
		if usedID == "" && *probe == "" && *wake == "" && *sleep == "" && *disable == "" && *enable == "" {
			if *asJSON {
				_ = writeJSON(stdout, map[string]string{"removed": *remove})
			} else {
				fmt.Fprintf(stdout, "removed provider %s\n", *remove)
			}
			return exitOK
		}
	}

	var shown []wire.ProviderStatus
	if usedID != "" {
		p, err := c.setUsed(ctx, usedID, usedMin)
		if err != nil {
			return fail(stderr, "providers", err)
		}
		shown = append(shown, p)
	}
	if *probe != "" {
		p, err := c.probe(ctx, *probe)
		if err != nil {
			return fail(stderr, "providers", err)
		}
		shown = append(shown, p)
	}
	if *disable != "" {
		p, err := c.setDisabled(ctx, *disable, true)
		if err != nil {
			return fail(stderr, "providers", err)
		}
		shown = append(shown, p)
	}
	if *enable != "" {
		p, err := c.setDisabled(ctx, *enable, false)
		if err != nil {
			return fail(stderr, "providers", err)
		}
		shown = append(shown, p)
	}
	if *wake != "" {
		p, err := c.power(ctx, *wake, "wake")
		if err != nil {
			return fail(stderr, "providers", err)
		}
		shown = append(shown, p)
	}
	if *sleep != "" {
		p, err := c.power(ctx, *sleep, "sleep")
		if err != nil {
			return fail(stderr, "providers", err)
		}
		shown = append(shown, p)
	}
	if shown == nil {
		st, err := c.status(ctx)
		if err != nil {
			return fail(stderr, "providers", err)
		}
		shown = st.Providers
	}
	if *asJSON {
		if shown == nil {
			shown = []wire.ProviderStatus{}
		}
		_ = writeJSON(stdout, shown)
		return exitOK
	}
	if len(shown) == 0 {
		fmt.Fprintln(stdout, "no providers configured")
		return exitOK
	}
	printProviders(stdout, shown, *probe != "")
	return exitOK
}
