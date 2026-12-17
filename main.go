package main

import (
	_ "embed"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"fyne.io/systray"
)

//go:embed icon.ico
var iconNormal []byte

//go:embed icon-unchecked.ico
var iconUnchecked []byte

//go:embed icon-out-of-date.ico
var iconOutOfDate []byte

const (
	retryAfter = 3 * time.Minute
	workers    = 4
)

// The default value is 12 hours. You can override it at build time with -ldflags "-X main.intervalText=6h".
var intervalText = "12h"

// Interval is the parsed value of intervalText. If invalid, the default value is used.
var interval = parseInterval(intervalText)

// en: parseInterval converts a string to time.Duration. If the value is invalid or less than or equal to 0, it returns 12 hours.
func parseInterval(s string) time.Duration {
	const fallback = 12 * time.Hour
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

var errAllFailed = errors.New("fetch failed for all repositories (network unavailable?)")

func run(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	// Hide console window
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func listRepos() ([]string, error) {
	out, err := run("", "ghq", "list", "-p")
	if err != nil {
		return nil, err
	}
	var repos []string
	for l := range strings.SplitSeq(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			repos = append(repos, l)
		}
	}
	return repos, nil
}

const maxNotifyNames = 3

func joinFileNames(behinds []string, sep string) string {
	names := make([]string, 0, len(behinds))
	for _, p := range behinds {
		names = append(names, filepath.Base(p))
	}
	if len(names) <= maxNotifyNames {
		return strings.Join(names, sep)
	}
	return strings.Join(names[:maxNotifyNames], sep) + fmt.Sprintf(" (+%d)", len(names)-maxNotifyNames)
}

func isBehind(path string) (bool, error) {
	if _, err := run(path, "git", "fetch", "--quiet"); err != nil {
		return false, err
	}
	out, err := run(path, "git", "rev-list", "--count", "HEAD..@{u}")
	if err != nil {
		return false, nil // no upstream, detached HEAD, etc.
	}
	return out != "0", nil
}

type result struct {
	behinds []string
	failed  int
	total   int
}

func checkAll(onProgress func(done, total int)) (result, error) {
	repos, err := listRepos()
	if err != nil {
		return result{}, err
	}
	var (
		mu      sync.Mutex
		behinds []string
		failed  int
		done    int
		wg      sync.WaitGroup
		ch      = make(chan string)
	)
	for range workers {
		wg.Go(func() {
			for p := range ch {
				b, err := isBehind(p)
				mu.Lock()
				switch {
				case err != nil:
					failed++
				case b:
					behinds = append(behinds, p)
				}
				done++
				d := done
				mu.Unlock()
				onProgress(d, len(repos))
			}
		})
	}
	for _, r := range repos {
		ch <- r
	}
	close(ch)
	wg.Wait()
	sort.Strings(behinds)

	res := result{behinds: behinds, failed: failed, total: len(repos)}
	if 0 < len(repos) && failed == len(repos) {
		return res, errAllFailed
	}
	return res, nil
}

func updateAll(paths []string) (ok int) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	sem := make(chan struct{}, workers)
	for _, p := range paths {
		wg.Add(1)
		sem <- struct{}{}
		go func(p string) {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := run(p, "git", "pull", "--ff-only", "--quiet"); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}(p)
	}
	wg.Wait()
	return
}

func main() { systray.Run(onReady, nil) }

func onReady() {
	systray.SetIcon(iconUnchecked)
	systray.SetTitle("mihari")
	systray.SetTooltip("mihari")

	mStatus := systray.AddMenuItem("Unchecked", "")
	mStatus.Disable()
	systray.AddSeparator()
	mCheck := systray.AddMenuItem("Check now", "")
	mUpdate := systray.AddMenuItem("Update", "")
	mUpdate.Hide()
	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit", "")

	var (
		busy    sync.Mutex
		behinds []string
	)

	check := func() bool {
		if !busy.TryLock() {
			return false
		}
		defer busy.Unlock()

		mCheck.Disable()
		defer mCheck.Enable()

		systray.SetIcon(iconUnchecked)
		systray.SetTooltip("mihari: checking...")

		res, err := checkAll(func(d, t int) {
			title := fmt.Sprintf("Checking (%d/%d)", d, t)
			mStatus.SetTitle(title)
			systray.SetTooltip("mihari: " + strings.ToLower(title))
		})
		now := time.Now().Format("15:04")
		if err != nil {
			mStatus.SetTitle(fmt.Sprintf("ERROR (%s): %s", now, err))
			systray.SetTooltip("mihari: check failed")
			return true
		}

		behinds = res.behinds
		suffix := ""
		if 0 < res.failed {
			suffix = fmt.Sprintf(", %d failed", res.failed)
		}
		if len(res.behinds) == 0 {
			systray.SetIcon(iconNormal)
			mStatus.SetTitle(fmt.Sprintf("Up-to-date (%s%s)", now, suffix))
			mUpdate.Hide()
			systray.SetTooltip("mihari: up-to-date" + suffix)
			return 0 < res.failed
		}
		systray.SetIcon(iconOutOfDate)
		mStatus.SetTitle(fmt.Sprintf("%d updates available (%s%s)", len(res.behinds), now, suffix))
		mUpdate.SetTitle(fmt.Sprintf("Update %d", len(res.behinds)))
		mUpdate.Show()

		systray.SetTooltip(fmt.Sprintf("mihari: %d updates available (%s)", len(res.behinds), joinFileNames(res.behinds, ", ")))

		return 0 < res.failed
	}

	update := func() {
		if !busy.TryLock() {
			return
		}
		targets := behinds
		mStatus.SetTitle("Updating...")
		systray.SetTooltip("mihari: updating...")
		updateAll(targets)
		busy.Unlock()
		check()
	}

	// If a retry is needed, retry after retryAfter and repeat until successful.
	var retryTimer *time.Timer
	var retryMu sync.Mutex
	var runCheck func()
	runCheck = func() {
		need := check()
		retryMu.Lock()
		defer retryMu.Unlock()
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
		}
		if need {
			retryTimer = time.AfterFunc(retryAfter, runCheck)
		}
	}

	go runCheck()
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				go runCheck()
			case <-mCheck.ClickedCh:
				go runCheck()
			case <-mUpdate.ClickedCh:
				go update()
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()
}
