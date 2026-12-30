import React, { useEffect, useState } from 'react';
import { useShallow } from 'zustand/react/shallow';
import { getDesktopBridge } from './api/bridge';
import { AddServerModal } from './components/AddServerModal';
import { BottomStatusBar } from './components/BottomStatusBar';
import { CommandPalette } from './components/CommandPalette';
import { MainWorkspace } from './components/MainWorkspace';
import { MemoryInsightsDrawer } from './components/MemoryInsightsDrawer';
import { useHasSidebarPluginWidgets } from './components/PluginWidgets';
import { TidyMemoryConfirmDialog } from './components/TidyMemoryConfirmDialog';
import {
  RightInspector,
  hasWorkerInspectorDetails,
  isSecretaryActiveSession,
} from './components/RightInspector';
import { SessionSidebar } from './components/SessionSidebar';
import { SettingsModal } from './components/SettingsModal';
import { isTerminalToggleShortcut } from './components/ShellDrawer';
import { SimSandboxModal } from './components/SimSandboxModal';
import { WindowTitleBar } from './components/WindowTitleBar';
import { useI18nStore } from './i18n';
import {
  isEditableTarget,
  isImeComposingEvent,
  isTerminalTarget,
} from './utils/keyboard';
import {
  clearAllPendingDialogNotifications,
  formatShortServerName,
  isRemoteServerProfile,
  sessionCacheKey,
  useWorkbenchStore,
} from './store/workbenchStore';
import type { SessionSummary } from './types/protocol';

const EMPTY_SESSIONS: SessionSummary[] = [];

function isDocumentHidden(): boolean {
  if (typeof document === 'undefined') return false;
  return document.visibilityState === 'hidden' || Boolean(document.hidden);
}

export const App: React.FC = () => {
  const [windowMaximized, setWindowMaximized] = useState(false);
  const [windowHidden, setWindowHidden] = useState<boolean>(isDocumentHidden);
  const [windowFocused, setWindowFocused] = useState<boolean>(true);
  const [windowMinimized, setWindowMinimized] = useState<boolean>(false);
  const animationsPaused = windowHidden || windowMinimized || !windowFocused;

  const {
    theme,
    themePreference,
    toast,
    leftSidebarOpen,
    bootstrap,
    setThemePreference,
    setCommandPaletteOpen,
    setAddServerModalOpen,
    openSettingsModal,
    setSettingsModalOpen,
    toggleShellDrawer,
    toggleLeftSidebar,
    toggleRightInspector,
    popBreadcrumb,
  } = useWorkbenchStore(
    useShallow((s) => ({
      theme: s.theme,
      themePreference: s.themePreference,
      toast: s.toast,
      leftSidebarOpen: s.leftSidebarOpen,
      bootstrap: s.bootstrap,
      setThemePreference: s.setThemePreference,
      setCommandPaletteOpen: s.setCommandPaletteOpen,
      setAddServerModalOpen: s.setAddServerModalOpen,
      openSettingsModal: s.openSettingsModal,
      setSettingsModalOpen: s.setSettingsModalOpen,
      toggleShellDrawer: s.toggleShellDrawer,
      toggleLeftSidebar: s.toggleLeftSidebar,
      toggleRightInspector: s.toggleRightInspector,
      popBreadcrumb: s.popBreadcrumb,
    })),
  );

  const hasSidebarPluginWidgets = useHasSidebarPluginWidgets();
  // Derived boolean selector: avoids re-rendering App on every WS event / turnsCache tick
  const showRightInspector = useWorkbenchStore((s) => {
    if (!s.rightInspectorOpen) return false;
    if (hasSidebarPluginWidgets) return true;
    const serverSessions =
      s.servers[s.selectedServerId]?.state?.sessions ?? EMPTY_SESSIONS;
    const activeSessionMeta = serverSessions.find(
      (sess) => sess.name === s.activeSessionName,
    );
    if (isSecretaryActiveSession(s.activeSessionName, activeSessionMeta)) {
      return true;
    }
    const activeCacheKey = sessionCacheKey(s.selectedServerId, s.activeSessionName);
    return hasWorkerInspectorDetails(s.inspectorCache[activeCacheKey], {
      activeSessionName: s.activeSessionName,
      turnsResp: s.turnsCache[activeCacheKey],
      serverSessions,
    });
  });

  const locale = useI18nStore((s) => s.locale);

  const { pwaSessionName, pwaRemoteLabel } = useWorkbenchStore(
    useShallow((s) => {
      const entry = s.servers[s.selectedServerId];
      const isRemote = isRemoteServerProfile(entry?.profile);
      return {
        pwaSessionName: s.activeSessionName,
        pwaRemoteLabel: isRemote
          ? formatShortServerName(entry?.profile.name) ||
            entry?.state?.server.ssh_host_label ||
            entry?.profile.ssh?.alias ||
            entry?.profile.ssh?.hostName ||
            ''
          : '',
      };
    }),
  );

  useEffect(() => {
    const bridge = getDesktopBridge();
    if (bridge.hasCustomTitlebar ?? bridge.isElectron) return;
    const parts: string[] = [];
    if (pwaSessionName) parts.push(pwaSessionName);
    if (pwaRemoteLabel) parts.push(pwaRemoteLabel);
    const title = parts.length > 0 ? `${parts.join(' · ')} — Curia Workbench` : 'Curia Workbench';
    if (typeof bridge.syncWindowTitle === 'function') {
      bridge.syncWindowTitle(title);
    } else if (typeof document !== 'undefined') {
      document.title = title;
    }
  }, [pwaSessionName, pwaRemoteLabel]);

  useEffect(() => {
    void bootstrap();
    return () => {
      clearAllPendingDialogNotifications();
    };
  }, [bootstrap]);

  useEffect(() => {
    document.documentElement.setAttribute('data-theme', theme);
  }, [theme]);

  useEffect(() => {
    document.documentElement.lang = locale;
  }, [locale]);

  useEffect(() => {
    if (typeof document === 'undefined') return undefined;
    const syncVisibility = () => {
      setWindowHidden(isDocumentHidden());
    };
    const onBlur = () => {
      setWindowFocused(false);
    };
    const onFocus = () => {
      setWindowFocused(true);
      setWindowMinimized(false);
      setWindowHidden(isDocumentHidden());
    };
    syncVisibility();
    document.addEventListener('visibilitychange', syncVisibility);
    if (typeof window !== 'undefined') {
      window.addEventListener('blur', onBlur);
      window.addEventListener('focus', onFocus);
    }
    const bridge = getDesktopBridge();
    const offActivity =
      typeof bridge.onWindowActivityChange === 'function'
        ? bridge.onWindowActivityChange((act) => {
            setWindowFocused(Boolean(act.focused));
            setWindowMinimized(Boolean(act.minimized));
            setWindowHidden(Boolean(act.minimized) || !act.visible || isDocumentHidden());
          })
        : () => {};
    return () => {
      document.removeEventListener('visibilitychange', syncVisibility);
      if (typeof window !== 'undefined') {
        window.removeEventListener('blur', onBlur);
        window.removeEventListener('focus', onFocus);
      }
      offActivity();
    };
  }, []);

  useEffect(() => {
    if (typeof document === 'undefined') return undefined;
    const root = document.documentElement;
    if (windowHidden) {
      root.setAttribute('data-window-hidden', 'true');
    } else {
      root.removeAttribute('data-window-hidden');
    }
    root.classList.toggle('animations-paused', animationsPaused);
    return () => {
      root.removeAttribute('data-window-hidden');
      root.classList.remove('animations-paused');
    };
  }, [windowHidden, animationsPaused]);

  useEffect(() => {
    if (
      themePreference !== 'system' ||
      typeof window === 'undefined' ||
      typeof window.matchMedia !== 'function'
    ) {
      return;
    }
    const mql = window.matchMedia('(prefers-color-scheme: light)');
    const onChange = () => setThemePreference('system');
    if (typeof mql.addEventListener === 'function') {
      mql.addEventListener('change', onChange);
      return () => mql.removeEventListener('change', onChange);
    }
    return undefined;
  }, [themePreference, setThemePreference]);

  useEffect(() => {
    const onTerminalShortcutCapture = (e: KeyboardEvent) => {
      if (isTerminalToggleShortcut(e)) {
        e.preventDefault();
        e.stopPropagation();
        if (!e.repeat) {
          void toggleShellDrawer();
        }
      }
    };
    const onTerminalShortcutKeyPressCapture = (e: KeyboardEvent) => {
      if (isTerminalToggleShortcut(e)) {
        e.preventDefault();
        e.stopPropagation();
      }
    };
    window.addEventListener('keydown', onTerminalShortcutCapture, true);
    window.addEventListener('keypress', onTerminalShortcutKeyPressCapture, true);
    return () => {
      window.removeEventListener('keydown', onTerminalShortcutCapture, true);
      window.removeEventListener('keypress', onTerminalShortcutKeyPressCapture, true);
    };
  }, [toggleShellDrawer]);

  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (isImeComposingEvent(e)) return;
      const st = useWorkbenchStore.getState();
      if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === 'q') {
        const bridge = getDesktopBridge();
        if (typeof bridge.requestQuit === 'function') {
          e.preventDefault();
          if (!e.repeat) {
            void bridge.requestQuit();
          }
          return;
        }
      }

      if (e.key === 'Escape') {
        if (e.defaultPrevented) {
          return;
        }
        if (
          st.commandPaletteOpen ||
          st.addServerModalOpen ||
          st.memoryInsightsOpen ||
          st.tidyMemoryDialogOpen ||
          st.simModalOpen ||
          st.settingsModalOpen
        ) {
          if (st.commandPaletteOpen) {
            setCommandPaletteOpen(false);
          } else if (st.settingsModalOpen) {
            setSettingsModalOpen(false);
          } else if (st.addServerModalOpen) {
            setAddServerModalOpen(false);
          }
          return;
        }
        if (isTerminalTarget(e.target) || isEditableTarget(e.target)) {
          return;
        }
        void popBreadcrumb();
        return;
      }

      // Never hijack terminal keystrokes (Ctrl+K, Ctrl+B, Ctrl+C/D/R/L/U/W/A/E,
      // arrows, Tab, F1, j/k, Enter, etc.) while focus is inside any terminal surface.
      if (isTerminalTarget(e.target)) {
        return;
      }

      if ((e.metaKey || e.ctrlKey) && !e.altKey && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        setCommandPaletteOpen(!st.commandPaletteOpen);
        return;
      }
      if ((e.metaKey || e.ctrlKey) && !e.altKey && e.key.toLowerCase() === 'b') {
        e.preventDefault();
        if (e.shiftKey) {
          toggleRightInspector();
        } else {
          toggleLeftSidebar();
        }
        return;
      }
      if ((e.metaKey || e.ctrlKey) && !e.altKey && e.key === ',') {
        e.preventDefault();
        if (st.settingsModalOpen) {
          setSettingsModalOpen(false);
        } else {
          openSettingsModal('appearance');
        }
        return;
      }
      if (e.key === 'F1') {
        e.preventDefault();
        openSettingsModal('shortcuts');
        return;
      }
    };

    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [
    setCommandPaletteOpen,
    setAddServerModalOpen,
    openSettingsModal,
    setSettingsModalOpen,
    toggleLeftSidebar,
    toggleRightInspector,
    popBreadcrumb,
  ]);

  const gridCols = [
    leftSidebarOpen ? '264px' : '',
    'minmax(0, 1fr)',
    showRightInspector ? '316px' : '',
  ]
    .filter(Boolean)
    .join(' ');

  return (
    <div
      className={`app-frame ${windowMaximized ? 'maximized' : ''} ${animationsPaused ? 'animations-paused' : ''}`.trim()}
      data-theme={theme}
      data-window-hidden={windowHidden ? 'true' : undefined}
    >
      <WindowTitleBar onMaximizedChange={setWindowMaximized} />
      <div
        className="workbench-shell"
        data-theme={theme}
        style={{ gridTemplateColumns: gridCols }}
      >
        {leftSidebarOpen && <SessionSidebar />}
        <MainWorkspace />
        {showRightInspector && <RightInspector />}

        <CommandPalette />
        <AddServerModal />
        <MemoryInsightsDrawer />
        <TidyMemoryConfirmDialog />
        <SimSandboxModal />
        <SettingsModal />

        {toast && (
          <div className={`toast ${toast.kind}`} role="status">
            {toast.message}
          </div>
        )}
      </div>
      <BottomStatusBar />
    </div>
  );
};
