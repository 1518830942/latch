package nativeui

import (
	"fmt"
	"strings"
	"time"

	"github.com/1518830942/latch/internal/service/vault"
	"github.com/egoist/mygo/ui"
)

type keySource uint8

const (
	keySourceRoot keySource = iota
	keySourceSuperInput
	keySourceDrawerInput
	keySourcePluginInput
)

func isPrimaryMod(mods ui.Modifiers) bool {
	hasCmdOrCtrl := (mods & (ui.Super | ui.Ctrl)) != 0
	hasAltOrShift := (mods & (ui.Alt | ui.Shift)) != 0
	return hasCmdOrCtrl && !hasAltOrShift
}

func digitIndexFromKey(k ui.Key) (int, bool) {
	switch k {
	case ui.Key1:
		return 0, true
	case ui.Key2:
		return 1, true
	case ui.Key3:
		return 2, true
	case ui.Key4:
		return 3, true
	case ui.Key5:
		return 4, true
	case ui.Key6:
		return 5, true
	case ui.Key7:
		return 6, true
	case ui.Key8:
		return 7, true
	case ui.Key9:
		return 8, true
	default:
		return -1, false
	}
}

// HandleWindowHidden records the exact timestamp and clipboard fingerprint when the launcher hides.
func (a *App) HandleWindowHidden() {
	if a == nil || a.closed.Load() {
		return
	}
	now := a.now()
	a.hideMu.Lock()
	a.lastHiddenAt = now
	a.hideMu.Unlock()

	a.postUI(func() {
		if a.launchingAppKey.Peek() != "" {
			a.clearLaunchingState()
			a.query.Set("")
			a.selectedIdx.Set(0)
		}
		a.dismissClipboardHint()
		a.disarmBackspaceGuard()
	})
}

// HandleWindowShown evaluates idle auto-return-to-home timeout and non-intrusively probes
// fresh clipboard items for the 5-second summon light strip.
func (a *App) HandleWindowShown() {
	if a == nil || a.closed.Load() {
		return
	}
	a.hideMu.Lock()
	hiddenAt := a.lastHiddenAt
	a.hideMu.Unlock()

	a.postUI(func() {
		now := a.now()
		cfg := a.currentSettingsConfig()

		// 1. Auto-return to clean Home if hidden duration exceeded AutoResetSec and no uncommitted chips exist.
		if cfg.AutoResetSec > 0 && !hiddenAt.IsZero() && len(a.chips.Peek()) == 0 {
			if now.Sub(hiddenAt) >= time.Duration(cfg.AutoResetSec)*time.Second {
				a.resetDirectlyToHome()
			}
		}

		// 2. Non-intrusive 5-second clipboard summon hint (never steals input caret).
		if cfg.ClipboardSense &&
			a.query.Peek() == "" &&
			len(a.chips.Peek()) == 0 &&
			a.runningPluginID.Peek() == "" &&
			!a.lightboxOpen.Peek() &&
			!a.actionPanelOpen.Peek() {
			chips, hash, summary := a.peekClipboardForSummonHint()
			if len(chips) > 0 && hash != "" {
				isNewCopy := hash != a.lastClipHash
				withinFiveSec := !a.lastClipSeenAt.IsZero() && now.Sub(a.lastClipSeenAt) <= clipboardHintTimeout
				if isNewCopy || withinFiveSec {
					if isNewCopy {
						a.lastClipHash = hash
						a.lastClipSeenAt = now
					}
					a.clipHintChips = chips
					a.clipHintLabel.Set(summary)
					expireAt := now.Add(clipboardHintTimeout)
					a.clipHintUntil = expireAt
					a.clipHintVisible.Set(true)
					a.scheduleUIAfter(clipboardHintTimeout+25*time.Millisecond, func() {
						if a.clipHintVisible.Peek() && !a.now().Before(a.clipHintUntil) {
							a.dismissClipboardHint()
						}
					})
				}
			}
		}
	})
}

// ExpireClipboardHintIfDue checks and dismisses the 5-second clipboard hint if its TTL has elapsed.
func (a *App) ExpireClipboardHintIfDue() {
	if a == nil {
		return
	}
	a.postUI(func() {
		if a.clipHintVisible.Peek() && !a.clipHintUntil.IsZero() && !a.now().Before(a.clipHintUntil) {
			a.dismissClipboardHint()
		}
	})
}

func (a *App) resetDirectlyToHome() {
	a.closeLightbox()
	a.closeActionPanel()
	a.exitRunningPlugin()
	a.closeAllDrawers()
	a.dismissClipboardHint()
	a.clearChipsAndQuery()
	a.vaultProjectFilter.Set("")
	a.tab.Set(TabApps)
	a.selectedIdx.Set(0)
	a.focusSuperInput()
}

// HandleKeyEvent routes keyboard input strictly through 6 isolated priority layers
// so active modals, overlays, plugins, or drawers never leak events into underlying lists.
func (a *App) HandleKeyEvent(ev ui.KeyEvent, source keySource) bool {
	if a == nil {
		return false
	}

	// Layer 1: High-res image preview lightbox open
	if a.lightboxOpen.Peek() {
		return a.handleLightboxKey(ev)
	}

	// Layer 2: Unified action panel open
	if a.actionPanelOpen.Peek() {
		return a.handleActionPanelKey(ev)
	}

	// Layer 3: "/" slash command overlay or "@" target selector active
	if a.runningPluginID.Peek() == "" {
		if handled, active := a.handleCommandOverlayKey(ev); active {
			return handled
		}
	}

	// Layer 4: Running JS plugin active (runningPluginID != "")
	if a.runningPluginID.Peek() != "" {
		return a.handleRunningPluginKey(ev, source)
	}

	// Layer 5: Any inline drawer form open on the active tab
	if a.hasActiveDrawer() {
		return a.handleDrawerLayerKey(ev, source)
	}

	// Layer 6: Main list & inline context chips normal state
	return a.handleNormalListKey(ev)
}

func (a *App) handleLightboxKey(ev ui.KeyEvent) bool {
	if ev.Key == ui.KeyEscape || ev.Key == ui.KeySpace {
		a.closeLightbox()
		return true
	}
	// Intercept 100% of all other keys while lightbox is active.
	return true
}

func (a *App) handleActionPanelKey(ev ui.KeyEvent) bool {
	filtered := a.actionIndex.Filter(a.actionQuery.Peek())
	modPrimary := isPrimaryMod(ev.Mods)

	if ev.Key == ui.KeyEscape || (modPrimary && ev.Key == ui.KeyK) {
		a.closeActionPanel()
		return true
	}

	if ev.Mods == 0 {
		switch ev.Key {
		case ui.KeyUp:
			if len(filtered) > 0 {
				next := max(0, a.actionSelectedIdx.Peek()-1)
				if next != a.actionSelectedIdx.Peek() {
					a.actionSelectedIdx.Set(next)
					a.confirmGuard.SyncTarget(a.actionTargetID + "::" + filtered[next].ID)
					a.confirmGuard.Reset()
					a.confirmArmedActionID.Set("")
				}
			}
			return true
		case ui.KeyDown:
			if len(filtered) > 0 {
				next := min(len(filtered)-1, a.actionSelectedIdx.Peek()+1)
				if next != a.actionSelectedIdx.Peek() {
					a.actionSelectedIdx.Set(next)
					a.confirmGuard.SyncTarget(a.actionTargetID + "::" + filtered[next].ID)
					a.confirmGuard.Reset()
					a.confirmArmedActionID.Set("")
				}
			}
			return true
		case ui.KeyEnter:
			a.executeActionPanelAt(a.actionSelectedIdx.Peek())
			return true
		case ui.KeyTab:
			return true
		}
	}

	if modPrimary {
		if dIdx, ok := digitIndexFromKey(ev.Key); ok {
			if dIdx < len(filtered) {
				if a.actionSelectedIdx.Peek() != dIdx {
					a.actionSelectedIdx.Set(dIdx)
					a.confirmGuard.Reset()
					a.confirmArmedActionID.Set("")
				}
				a.executeActionPanelAt(dIdx)
			}
			return true
		}
		switch ev.Key {
		case ui.KeyBackspace, ui.KeyEnter, ui.KeyZ:
			return true
		}
	}

	return false
}

func (a *App) executeActionPanelAt(idx int) {
	filtered := a.actionIndex.Filter(a.actionQuery.Peek())
	if idx < 0 || idx >= len(filtered) {
		return
	}
	act := filtered[idx]

	if act.Danger {
		now := a.now()
		confirmed, waitMore := a.confirmGuard.TryExecute(a.actionTargetID, act.ID, now)
		if waitMore || !confirmed {
			a.confirmArmedActionID.Set(act.ID)
			return
		}
		a.confirmArmedActionID.Set("")
	}

	a.closeActionPanel()
	if act.Run != nil {
		if err := act.Run(); err != nil {
			a.showError(err.Error())
		}
	}
}

func (a *App) handleCommandOverlayKey(ev ui.KeyEvent) (handled bool, active bool) {
	q := a.query.Peek()
	chips := a.chips.Peek()

	var slashItems []SlashCommand
	slashActive := false
	if len(chips) == 0 {
		slashItems, slashActive = MatchSlashCommands(q)
	}

	var atTargets []AtTarget
	var atPayload string
	atActive := false
	if !slashActive {
		atTargets, atPayload, atActive = a.atIndex.Match(q)
	}

	if !slashActive && !atActive {
		return false, false
	}

	count := len(slashItems)
	if atActive {
		count = len(atTargets)
	}

	modPrimary := isPrimaryMod(ev.Mods)

	if ev.Key == ui.KeyEscape {
		if modPrimary {
			a.resetDirectlyToHome()
			return true, true
		}
		a.query.Set("")
		a.overlaySelectedIdx.Set(0)
		return true, true
	}

	if ev.Mods == 0 {
		switch ev.Key {
		case ui.KeyUp:
			if count > 0 {
				cur := min(a.overlaySelectedIdx.Peek(), count-1)
				a.overlaySelectedIdx.Set(max(0, cur-1))
			}
			return true, true
		case ui.KeyDown:
			if count > 0 {
				cur := max(0, a.overlaySelectedIdx.Peek())
				a.overlaySelectedIdx.Set(min(count-1, cur+1))
			}
			return true, true
		case ui.KeyEnter, ui.KeyTab:
			if count > 0 {
				idx := max(0, min(a.overlaySelectedIdx.Peek(), count-1))
				if slashActive {
					a.executeSlashCommand(slashItems[idx])
				} else {
					a.executeAtTarget(atTargets[idx], atPayload)
				}
			}
			return true, true
		}
	}

	if modPrimary {
		if dIdx, ok := digitIndexFromKey(ev.Key); ok {
			if dIdx < count {
				a.overlaySelectedIdx.Set(dIdx)
				if slashActive {
					a.executeSlashCommand(slashItems[dIdx])
				} else {
					a.executeAtTarget(atTargets[dIdx], atPayload)
				}
			}
			return true, true
		}
		// Never allow Cmd+Backspace / Cmd+Z / Cmd+Enter / Cmd+K to mutate underlying todo/favorite items while overlay is open.
		switch ev.Key {
		case ui.KeyBackspace, ui.KeyDelete, ui.KeyZ, ui.KeyEnter, ui.KeyK:
			return true, true
		}
	}

	return false, true
}

func (a *App) executeSlashCommand(cmd SlashCommand) {
	a.query.Set("")
	a.overlaySelectedIdx.Set(0)
	a.switchTab(cmd.Tab)
	if cmd.IsUpdateCheck {
		a.triggerManualUpdateCheck()
	}
}

func (a *App) executeAtTarget(target AtTarget, argPayload string) {
	a.overlaySelectedIdx.Set(0)

	if target.Kind == AtKindPlugin {
		a.query.Set("")
		a.enterPlugin(target.ID, target.FeatureCode, argPayload)
		return
	}

	if target.Kind == AtKindProject {
		curChips := a.chips.Peek()
		var fileChips []ContextChip
		for _, c := range curChips {
			if c.Kind == ChipKindFile && c.FilePath != "" {
				fileChips = append(fileChips, c)
			}
		}

		// If file capsules are attached, archive directly into the chosen project on Enter!
		if len(fileChips) > 0 && a.svc.Vault != nil {
			reqs := make([]vault.FileInRequest, 0, len(fileChips))
			for _, fc := range fileChips {
				reqs = append(reqs, vault.FileInRequest{
					ProjectID:  target.ID,
					SourcePath: fc.FilePath,
					Note:       strings.TrimSpace(argPayload),
					Move:       false,
				})
			}
			a.executeVaultArchiveRequests(reqs, target.ID, target.Title, func() {
				a.clearChipsAndQuery()
				a.vaultProjectFilter.Set(target.ID)
				a.switchTab(TabVault)
			})
			return
		}

		a.query.Set("")
		a.vaultProjectFilter.Set(target.ID)
		a.switchTab(TabVault)
		a.showReceipt("已锁定归档项目：" + target.Title)
	}
}

func (a *App) handleRunningPluginKey(ev ui.KeyEvent, source keySource) bool {
	modPrimary := isPrimaryMod(ev.Mods)

	if ev.Key == ui.KeyEscape {
		if modPrimary {
			a.resetDirectlyToHome()
			return true
		}
		a.exitRunningPlugin()
		return true
	}

	// Inside a plugin's own TextInput or TextArea (such as quick-notes editor or bili-music search box),
	// Backspace, Cmd+Z, Cmd+Backspace, Enter, and typing belong 100% to the plugin input itself.
	if source == keySourcePluginInput {
		return false
	}

	pv := a.activePluginView.Peek()

	if ev.Mods == 0 && pv.Editor == nil && len(pv.Items) > 0 {
		switch ev.Key {
		case ui.KeyUp:
			cur := min(a.pluginSelectedIdx.Peek(), len(pv.Items)-1)
			a.pluginSelectedIdx.Set(max(0, cur-1))
			return true
		case ui.KeyDown:
			cur := max(0, a.pluginSelectedIdx.Peek())
			a.pluginSelectedIdx.Set(min(len(pv.Items)-1, cur+1))
			return true
		case ui.KeyEnter:
			idx := max(0, min(a.pluginSelectedIdx.Peek(), len(pv.Items)-1))
			it := pv.Items[idx]
			if len(it.Actions) > 0 && a.svc.Plugins != nil {
				actID := it.Actions[0].ID
				for _, pa := range it.Actions {
					if pa.Primary {
						actID = pa.ID
						break
					}
				}
				if _, err := a.svc.Plugins.DispatchAction(a.runningPluginID.Peek(), actID, it.ID); err != nil {
					a.showError(err.Error())
				}
			}
			return true
		}
	}

	// Block global host shortcuts (Cmd+Backspace, Cmd+Z, Cmd+1..9) from mutating hidden host tabs while a plugin runs.
	if modPrimary {
		switch ev.Key {
		case ui.KeyBackspace, ui.KeyDelete, ui.KeyZ, ui.KeyEnter, ui.KeyK:
			return true
		}
		if _, isDigit := digitIndexFromKey(ev.Key); isDigit {
			return true
		}
	}

	return false
}

func (a *App) handleDrawerLayerKey(ev ui.KeyEvent, source keySource) bool {
	modPrimary := isPrimaryMod(ev.Mods)

	if ev.Key == ui.KeyEscape {
		if modPrimary {
			a.resetDirectlyToHome()
			return true
		}
		a.closeActiveTabDrawer()
		return true
	}

	if source == keySourceDrawerInput {
		// Prevent Cmd+Backspace from reaching Layer 6 while editing a drawer field.
		if modPrimary && (ev.Key == ui.KeyBackspace || ev.Key == ui.KeyDelete) {
			return false
		}
		return false
	}

	if modPrimary {
		switch ev.Key {
		case ui.KeyBackspace, ui.KeyDelete, ui.KeyZ:
			return true
		}
	}
	return false
}

func (a *App) handleNormalListKey(ev ui.KeyEvent) bool {
	modPrimary := isPrimaryMod(ev.Mods)

	// 1. Two-stage Backspace guard on trailing context chips
	if ev.Mods == 0 && ev.Key == ui.KeyBackspace {
		updated, _, consumed := a.backspaceGuard.HandleBackspace(a.query.Peek(), a.chips.Peek())
		a.armedChipID.Set(a.backspaceGuard.ArmedChipID)
		if consumed {
			if len(updated) != len(a.chips.Peek()) {
				a.chips.Set(updated)
				a.lastAutoURLChip = nil
				a.selectedIdx.Set(0)
			}
			return true
		}
		return false
	}

	// Cursor navigation disarms any pending chip deletion highlight.
	if ev.Mods == 0 {
		switch ev.Key {
		case ui.KeyLeft, ui.KeyRight, ui.KeyHome, ui.KeyEnd:
			a.disarmBackspaceGuard()
			return false

		case ui.KeyUp:
			a.disarmBackspaceGuard()
			total := a.currentActiveListCount()
			if total > 0 {
				cur := min(a.selectedIdx.Peek(), total-1)
				a.selectedIdx.Set(max(0, cur-1))
			}
			return true

		case ui.KeyDown:
			a.disarmBackspaceGuard()
			total := a.currentActiveListCount()
			if total > 0 {
				cur := max(0, a.selectedIdx.Peek())
				a.selectedIdx.Set(min(total-1, cur+1))
			}
			return true

		case ui.KeyEnter:
			a.disarmBackspaceGuard()
			a.executeCurrentPrimaryAction()
			return true

		case ui.KeyTab:
			a.disarmBackspaceGuard()
			a.openActionPanelForCurrentSelection()
			return true

		case ui.KeyEscape:
			// Step 0: if waiting on a slow app launch, cancel wait and hide immediately
			if a.launchingAppKey.Peek() != "" {
				a.cancelLaunchVisualAndHide()
				return true
			}
			// Step 1: disarm pending Backspace chip warning
			if a.backspaceGuard.ArmedChipID != "" {
				a.disarmBackspaceGuard()
				return true
			}
			// Step 2: clear chips or input query
			if len(a.chips.Peek()) > 0 || a.query.Peek() != "" {
				a.clearChipsAndQuery()
				return true
			}
			// Step 3: retreat from sub-module back to Home
			if a.tab.Peek() != TabApps {
				a.vaultProjectFilter.Set("")
				a.switchTab(TabApps)
				return true
			}
			// Step 4: already on clean Home -> request host shell to hide panel
			a.requestHidePanel()
			return true
		}
	}

	if modPrimary {
		switch ev.Key {
		case ui.KeyEscape:
			a.resetDirectlyToHome()
			return true

		case ui.KeyK:
			a.disarmBackspaceGuard()
			a.openActionPanelForCurrentSelection()
			return true

		case ui.KeyEnter:
			a.disarmBackspaceGuard()
			a.executeCurrentSafeSecondaryAction()
			return true

		case ui.KeyC:
			// Allow native text copy if user actively selected a range inside Super Input.
			if a.superInputEl != nil && a.query.Peek() != "" {
				selStart, selEnd := a.superInputEl.TextSelection()
				if selStart != selEnd {
					return false
				}
			}
			return a.copyCurrentSelectionToClipboard()

		case ui.KeyBackspace, ui.KeyDelete:
			if len(a.chips.Peek()) > 0 {
				return true
			}
			return a.deleteCurrentInboxItemWithUndo()

		case ui.KeyZ:
			if a.tryRevertLastAutoURLChip() {
				return true
			}
			if a.tryExecuteSevenSecUndo() {
				return true
			}
			return false
		}

		if dIdx, ok := digitIndexFromKey(ev.Key); ok {
			a.disarmBackspaceGuard()
			a.executeListPrimaryAtIndex(dIdx)
			return true
		}
	}

	return false
}

func (a *App) tryRevertLastAutoURLChip() bool {
	rec := a.lastAutoURLChip
	if rec == nil || len(rec.chipIDs) == 0 {
		return false
	}
	if a.query.Peek() != rec.queryAfterPaste {
		a.lastAutoURLChip = nil
		return false
	}

	curChips := a.chips.Peek()
	idSet := make(map[string]struct{}, len(rec.chipIDs))
	for _, id := range rec.chipIDs {
		idSet[id] = struct{}{}
	}

	remaining := make([]ContextChip, 0, len(curChips))
	matchedCount := 0
	for _, c := range curChips {
		if _, match := idSet[c.ID]; match {
			matchedCount++
			continue
		}
		remaining = append(remaining, c)
	}
	if matchedCount == 0 {
		a.lastAutoURLChip = nil
		return false
	}

	a.lastAutoURLChip = nil
	a.disarmBackspaceGuard()
	a.chips.Set(remaining)
	a.query.Set(rec.restoreQuery)
	a.selectedIdx.Set(0)
	a.showReceipt("已还原链接为纯文本")
	return true
}

func (a *App) tryExecuteSevenSecUndo() bool {
	entry, ok := a.popValidUndo()
	if !ok {
		return false
	}

	switch entry.kind {
	case undoTodoDelete:
		if a.svc.Todo == nil {
			return false
		}
		restored, err := a.svc.Todo.Restore(entry.todoSnap)
		if err != nil {
			a.showError(err.Error())
			return true
		}
		a.bumpDataRev()
		a.showReceipt("已撤销删除待办：" + truncateValidRunes(restored.Title, 20))
		return true

	case undoTodoToggle:
		if a.svc.Todo == nil || entry.todoID == "" {
			return false
		}
		restored, err := a.svc.Todo.Toggle(entry.todoID)
		if err != nil {
			a.showError(err.Error())
			return true
		}
		a.bumpDataRev()
		a.showReceipt("已撤销状态变更：" + truncateValidRunes(restored.Title, 20))
		return true

	case undoFavDelete:
		if a.svc.Favorites == nil {
			return false
		}
		if err := a.svc.Favorites.Restore(entry.favItem); err != nil {
			a.showError(err.Error())
			return true
		}
		a.bumpDataRev()
		a.showReceipt("已撤销删除收藏：" + truncateValidRunes(entry.favItem.Title, 20))
		return true
	}

	return false
}

func (a *App) deleteCurrentInboxItemWithUndo() bool {
	q := a.query.Peek()
	idx := a.selectedIdx.Peek()

	switch a.tab.Peek() {
	case TabTodo:
		if a.svc.Todo == nil {
			return true
		}
		sum, err := a.svc.Todo.List(a.todoStatusFilter.Peek(), q)
		if err != nil || idx < 0 || idx >= len(sum.Items) {
			return true
		}
		target := sum.Items[idx]
		snap, delErr := a.svc.Todo.Delete(target.ID)
		if delErr != nil {
			a.showError(delErr.Error())
			return true
		}
		a.pushUndo(undoEntry{
			kind:     undoTodoDelete,
			todoSnap: snap,
		})
		if idx > 0 && idx >= len(sum.Items)-1 {
			a.selectedIdx.Set(idx - 1)
		}
		a.bumpDataRev()
		a.showReceipt(fmt.Sprintf("已删除待办（按 %s 撤销）", FormatModShortcut("Z")))
		return true

	case TabFavorites:
		if a.svc.Favorites == nil {
			return true
		}
		res, err := a.svc.Favorites.List(a.currentFavoritesFilter(q))
		if err != nil || idx < 0 || idx >= len(res.Items) {
			return true
		}
		target := res.Items[idx]
		deleted, delErr := a.svc.Favorites.Delete(target.ID)
		if delErr != nil {
			a.showError(delErr.Error())
			return true
		}
		a.pushUndo(undoEntry{
			kind:    undoFavDelete,
			favItem: deleted,
		})
		if idx > 0 && idx >= len(res.Items)-1 {
			a.selectedIdx.Set(idx - 1)
		}
		a.bumpDataRev()
		a.showReceipt(fmt.Sprintf("已删除收藏（按 %s 撤销）", FormatModShortcut("Z")))
		return true
	}

	return false
}

func (a *App) currentActiveListCount() int {
	if intents := a.currentSmartIntents(); len(intents) > 0 {
		return len(intents)
	}
	q := a.query.Peek()
	switch a.tab.Peek() {
	case TabApps:
		return len(a.buildHomeEntries(q))
	case TabFiles:
		return len(a.queryFileItems(q).Items)
	case TabVault:
		return len(a.queryVaultDocs(q))
	case TabTodo:
		items := a.queryTodoSummary(q).Items
		if len(items) == 0 && strings.TrimSpace(q) != "" {
			return 1
		}
		return len(items)
	case TabFavorites:
		return len(a.queryFavoritesResult(q).Items)
	case TabPlugins:
		return len(a.queryFilteredPlugins(q))
	default:
		return 0
	}
}

func (a *App) executeCurrentPrimaryAction() {
	a.executeListPrimaryAtIndex(a.selectedIdx.Peek())
}

func (a *App) executeListPrimaryAtIndex(idx int) {
	if intents := a.currentSmartIntents(); len(intents) > 0 {
		if idx < 0 {
			idx = 0
		}
		if idx < len(intents) {
			a.selectedIdx.Set(idx)
			a.executeSmartIntent(intents[idx])
		}
		return
	}

	q := a.query.Peek()
	switch a.tab.Peek() {
	case TabApps:
		rows := a.buildHomeEntries(q)
		if idx >= 0 && idx < len(rows) {
			a.selectedIdx.Set(idx)
			rows[idx].runPrimary()
		}

	case TabFiles:
		items := a.queryFileItems(q).Items
		if idx >= 0 && idx < len(items) && a.svc.Files != nil {
			a.selectedIdx.Set(idx)
			if err := a.svc.Files.Open(items[idx].Path); err != nil {
				a.showError(err.Error())
			}
		}

	case TabVault:
		docs := a.queryVaultDocs(q)
		if idx >= 0 && idx < len(docs) && a.svc.Vault != nil {
			a.selectedIdx.Set(idx)
			doc := docs[idx]
			if doc.ActiveVersionID != "" {
				if err := a.svc.Vault.OpenVersion(doc.ActiveVersionID); err != nil {
					a.showError(err.Error())
				}
			}
		}

	case TabTodo:
		if a.svc.Todo == nil {
			return
		}
		items := a.queryTodoSummary(q).Items
		trimmedQ := strings.TrimSpace(q)
		if len(items) == 0 && trimmedQ != "" {
			created, err := a.svc.Todo.Add(trimmedQ, "", "manual", "")
			if err != nil {
				a.showError(err.Error())
				return
			}
			a.query.Set("")
			a.selectedIdx.Set(0)
			a.bumpDataRev()
			a.showReceipt("已新建待办：" + truncateValidRunes(created.Title, 22))
			return
		}
		if idx >= 0 && idx < len(items) {
			a.selectedIdx.Set(idx)
			a.toggleTodoWithUndo(items[idx].ID)
		}

	case TabFavorites:
		items := a.queryFavoritesResult(q).Items
		if idx >= 0 && idx < len(items) && a.svc.Favorites != nil {
			a.selectedIdx.Set(idx)
			if err := a.svc.Favorites.Open(items[idx].ID); err != nil {
				a.showError(err.Error())
				return
			}
			a.bumpDataRev()
		}

	case TabPlugins:
		list := a.queryFilteredPlugins(q)
		if idx >= 0 && idx < len(list) && a.svc.Plugins != nil {
			a.selectedIdx.Set(idx)
			p := list[idx]
			if p.Enabled {
				a.query.Set("")
				a.enterPlugin(p.Manifest.ID, "", "")
			} else {
				if err := a.svc.Plugins.SetEnabled(p.Manifest.ID, true); err != nil {
					a.showError(err.Error())
					return
				}
				a.rebuildAtIndexSnapshot()
				a.bumpDataRev()
				a.showReceipt("已启用插件：" + p.Manifest.Name)
			}
		}
	}
}

func (a *App) executeCurrentSafeSecondaryAction() {
	if len(a.currentSmartIntents()) > 0 {
		intents := a.currentSmartIntents()
		if len(intents) > 1 {
			a.executeSmartIntent(intents[1])
		} else if len(intents) == 1 {
			a.executeSmartIntent(intents[0])
		}
		return
	}

	idx := a.selectedIdx.Peek()
	q := a.query.Peek()

	switch a.tab.Peek() {
	case TabApps:
		rows := a.buildHomeEntries(q)
		if idx >= 0 && idx < len(rows) && rows[idx].runSecondary != nil {
			rows[idx].runSecondary()
		}

	case TabFiles:
		items := a.queryFileItems(q).Items
		if idx >= 0 && idx < len(items) && a.svc.Files != nil {
			if err := a.svc.Files.Reveal(items[idx].Path); err != nil {
				a.showError(err.Error())
			}
		}

	case TabVault:
		docs := a.queryVaultDocs(q)
		if idx >= 0 && idx < len(docs) && a.svc.Vault != nil {
			if docs[idx].ActiveVersionID != "" {
				if err := a.svc.Vault.RevealVersion(docs[idx].ActiveVersionID); err != nil {
					a.showError(err.Error())
				}
			}
		}

	case TabTodo:
		items := a.queryTodoSummary(q).Items
		if idx >= 0 && idx < len(items) && a.svc.Todo != nil {
			it := items[idx]
			if len(it.Attachments) > 0 {
				if err := a.svc.Todo.OpenAttachment(it.Attachments[0]); err != nil {
					a.showError(err.Error())
				}
			} else {
				a.drawerTodoAttachID.Set(it.ID)
				a.todoAttachInput.Set("")
			}
		}

	case TabFavorites:
		items := a.queryFavoritesResult(q).Items
		if idx >= 0 && idx < len(items) && a.svc.Favorites != nil {
			if err := a.svc.Favorites.OpenKeepUnread(items[idx].ID); err != nil {
				a.showError(err.Error())
				return
			}
			a.showReceipt("已打开链接（保留未看状态）")
		}

	case TabPlugins:
		// Strict safety rule: Cmd+Enter on Plugin Center NEVER triggers uninstall!
		// Only safe enable / reload actions are executed here; uninstall requires Action Panel + ConfirmGuard.
		list := a.queryFilteredPlugins(q)
		if idx >= 0 && idx < len(list) && a.svc.Plugins != nil {
			p := list[idx]
			if !p.Enabled {
				if err := a.svc.Plugins.SetEnabled(p.Manifest.ID, true); err != nil {
					a.showError(err.Error())
					return
				}
				a.rebuildAtIndexSnapshot()
				a.bumpDataRev()
				a.showReceipt("已启用插件：" + p.Manifest.Name)
			} else {
				// Reload safely by cycling enabled state without touching data or uninstalling.
				_ = a.svc.Plugins.SetEnabled(p.Manifest.ID, false)
				if err := a.svc.Plugins.SetEnabled(p.Manifest.ID, true); err != nil {
					a.showError(err.Error())
					return
				}
				a.rebuildAtIndexSnapshot()
				a.bumpDataRev()
				a.showReceipt("已重载插件：" + p.Manifest.Name)
			}
		}
	}
}

func (a *App) openActionPanelForCurrentSelection() {
	if len(a.currentSmartIntents()) > 0 {
		intents := a.currentSmartIntents()
		acts := make([]ActionItem, len(intents))
		for i := range intents {
			it := intents[i]
			acts[i] = ActionItem{
				ID:       it.ID,
				Title:    it.Title,
				Subtitle: it.Subtitle,
				Shortcut: FormatIndexShortcut(i),
				Run: func() error {
					a.executeSmartIntent(it)
					return nil
				},
			}
		}
		a.openActionPanel("smart_intents", "已带入内容动作", acts)
		return
	}

	idx := a.selectedIdx.Peek()
	q := a.query.Peek()

	switch a.tab.Peek() {
	case TabApps:
		rows := a.buildHomeEntries(q)
		if idx >= 0 && idx < len(rows) && rows[idx].buildActions != nil {
			a.openActionPanel(rows[idx].id, rows[idx].title, rows[idx].buildActions())
		}
	case TabFiles:
		items := a.queryFileItems(q).Items
		if idx >= 0 && idx < len(items) {
			it := items[idx]
			a.openActionPanel(it.Path, it.Name, a.buildFileActions(it))
		}
	case TabVault:
		docs := a.queryVaultDocs(q)
		if idx >= 0 && idx < len(docs) {
			doc := docs[idx]
			a.openActionPanel(doc.ID, doc.DocName+doc.Ext, a.buildVaultDocActions(doc))
		}
	case TabTodo:
		items := a.queryTodoSummary(q).Items
		if idx >= 0 && idx < len(items) {
			it := items[idx]
			a.openActionPanel(it.ID, it.Title, a.buildTodoActions(it))
		}
	case TabFavorites:
		items := a.queryFavoritesResult(q).Items
		if idx >= 0 && idx < len(items) {
			it := items[idx]
			a.openActionPanel(it.ID, it.Title, a.buildFavoriteActions(it))
		}
	case TabPlugins:
		list := a.queryFilteredPlugins(q)
		if idx >= 0 && idx < len(list) {
			p := list[idx]
			a.openActionPanel(p.Manifest.ID, p.Manifest.Name, a.buildPluginCenterActions(p))
		}
	}
}

func (a *App) copyCurrentSelectionToClipboard() bool {
	idx := a.selectedIdx.Peek()
	q := a.query.Peek()
	var val string

	switch a.tab.Peek() {
	case TabApps:
		rows := a.buildHomeEntries(q)
		if idx >= 0 && idx < len(rows) {
			val = rows[idx].copyText
		}
	case TabFiles:
		items := a.queryFileItems(q).Items
		if idx >= 0 && idx < len(items) {
			val = items[idx].Path
		}
	case TabVault:
		docs := a.queryVaultDocs(q)
		if idx >= 0 && idx < len(docs) {
			val = docs[idx].ActiveFilePath
		}
	case TabTodo:
		items := a.queryTodoSummary(q).Items
		if idx >= 0 && idx < len(items) {
			val = items[idx].Title
			if strings.TrimSpace(items[idx].Note) != "" {
				val += "\n" + items[idx].Note
			}
		}
	case TabFavorites:
		items := a.queryFavoritesResult(q).Items
		if idx >= 0 && idx < len(items) {
			val = items[idx].URL
		}
	case TabPlugins:
		list := a.queryFilteredPlugins(q)
		if idx >= 0 && idx < len(list) {
			val = list[idx].Manifest.ID
		}
	}

	if strings.TrimSpace(val) == "" {
		return false
	}
	a.writeTextToClipboard(val)
	a.showReceipt("已复制到剪贴板")
	return true
}

func (a *App) writeTextToClipboard(val string) {
	if ctx := a.activeUICtx(); ctx != nil {
		ctx.WriteClipboard(val)
	}
}
