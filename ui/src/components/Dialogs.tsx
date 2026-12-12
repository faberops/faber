import { Dialog } from '@base-ui/react/dialog';
import { useEffect, useRef, useState, type ReactNode, type RefObject } from 'react';
import { parseUnifiedDiff } from '../format';
import type { Pause, UpgradeQuarantineRequest } from '../types';
import type { ViewKey } from '../urlState';
import { Copy } from './Badge';
import { BrandMark, CloseIcon, MoonIcon, NavIcon, SunIcon } from './Icons';

export function useDialogFocusRestore(open: boolean) {
  const prevFocusRef = useRef<HTMLElement | null>(null);
  const wasOpenRef = useRef(false);

  useEffect(() => {
    if (open && !wasOpenRef.current) {
      const active = document.activeElement;
      prevFocusRef.current = active instanceof HTMLElement ? active : null;
    } else if (!open && wasOpenRef.current) {
      const target = prevFocusRef.current;
      prevFocusRef.current = null;
      if (target && target.isConnected) {
        window.requestAnimationFrame(() => {
          if (target.isConnected) target.focus();
        });
      }
    }
    wasOpenRef.current = open;
  }, [open]);
}

export function useMobileSheetFocus(
  active: boolean,
  focusKey: string | null,
  backBtnRef: RefObject<HTMLButtonElement | null>,
) {
  useEffect(() => {
    if (!active) return;
    const sheet = backBtnRef.current?.closest('[role="dialog"]');
    if (!sheet) return;
    const trap = (e: KeyboardEvent) => {
      if (e.key !== 'Tab' || !sheet.contains(e.target as Node)) return;
      const controls = Array.from(sheet.querySelectorAll<HTMLElement>(
        'button:enabled, input:enabled, textarea:enabled, select:enabled, a[href], [tabindex="0"]',
      )).filter((el) => el.tabIndex >= 0 && el.getClientRects().length);
      const first = controls[0];
      const last = controls.at(-1);
      if (e.target === (e.shiftKey ? first : last)) {
        e.preventDefault();
        (e.shiftKey ? last : first)?.focus();
      }
    };
    document.addEventListener('keydown', trap);
    return () => document.removeEventListener('keydown', trap);
  }, [active, backBtnRef]);

  useEffect(() => {
    if (!active) return;
    const frame = requestAnimationFrame(() => backBtnRef.current?.focus());
    return () => cancelAnimationFrame(frame);
  }, [active, focusKey, backBtnRef]);
}

export function PauseDialog(props: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  pause: Pause | null;
  readOnly: boolean;
  busy: boolean;
  onConfirm: (paused: boolean, reason: string) => void;
}) {
  useDialogFocusRestore(props.open);
  const isPaused = Boolean(props.pause?.paused);
  const [reason, setReason] = useState('');
  const [touched, setTouched] = useState(false);

  useEffect(() => {
    if (props.open) {
      setReason('');
      setTouched(false);
    }
  }, [props.open]);

  const targetPaused = !isPaused;
  const reasonMissing = targetPaused && reason.trim().length === 0;
  const showReasonError = touched && reasonMissing;
  const canSubmit = !props.busy && !reasonMissing;

  return (
    <Dialog.Root open={props.open} onOpenChange={props.onOpenChange}>
      <Dialog.Portal>
        <Dialog.Backdrop className="dlg-backdrop" />
        <Dialog.Popup className="dlg" aria-modal="true">
          <div className="dlg-head">
            <Dialog.Title className="dlg-title">
              {props.readOnly
                ? isPaused
                  ? 'Autonomy is paused'
                  : 'Autonomy is running'
                : targetPaused
                  ? 'Pause all automation'
                  : 'Resume automation'}
            </Dialog.Title>
            <Dialog.Close className="icon-btn" aria-label="Close dialog">
              <CloseIcon />
            </Dialog.Close>
          </div>
          <div className="dlg-body">
            {props.readOnly ? (
              <>
                <p className="dlg-desc">
                  This console runs in read-only mode. Change the kill switch from the CLI instead.
                </p>
                <div className="cmd-row">
                  <code className="mono">
                    {isPaused ? 'faberctl resume' : 'faberctl pause --reason "incident response"'}
                  </code>
                  <Copy
                    text={isPaused ? 'faberctl resume' : 'faberctl pause --reason "incident response"'}
                    label="CLI command"
                  />
                </div>
              </>
            ) : targetPaused ? (
              <form
                noValidate
                onSubmit={(e) => {
                  e.preventDefault();
                  setTouched(true);
                  if (canSubmit) props.onConfirm(true, reason.trim());
                }}
              >
                <p className="dlg-desc">
                  Pausing halts new automated actions across the controller until an operator resumes autonomy.
                </p>
                <label className="field-label" htmlFor="pause-reason">
                  Reason (required)
                </label>
                <input
                  id="pause-reason"
                  autoFocus
                  className="text-input"
                  value={reason}
                  onChange={(e) => {
                    setReason(e.target.value);
                    if (!touched) setTouched(true);
                  }}
                  placeholder="Maintenance window or active incident"
                  aria-invalid={showReasonError || undefined}
                  aria-describedby={showReasonError ? 'pause-reason-error' : undefined}
                  required
                />
                {showReasonError ? (
                  <p id="pause-reason-error" className="field-error" role="alert">
                    Enter a reason before pausing automation.
                  </p>
                ) : null}
                <div className="dlg-actions">
                  <Dialog.Close className="btn btn-sm-h" disabled={props.busy}>Cancel</Dialog.Close>
                  <button type="submit" className="btn-danger-solid btn-sm-h" disabled={!canSubmit}>
                    {props.busy ? 'Pausing' : 'Pause automation'}
                  </button>
                </div>
              </form>
            ) : (
              <form
                onSubmit={(e) => {
                  e.preventDefault();
                  if (!props.busy) props.onConfirm(false, reason.trim() || 'Resumed from Proba');
                }}
              >
                <p className="dlg-desc">
                  {props.pause?.reason
                    ? `Currently paused: ${props.pause.reason}. Resuming re-enables triggers and approved actions.`
                    : 'Resuming re-enables triggers and approved actions.'}
                </p>
                <label className="field-label" htmlFor="resume-reason">
                  Note (optional)
                </label>
                <input
                  id="resume-reason"
                  autoFocus
                  className="text-input"
                  value={reason}
                  onChange={(e) => setReason(e.target.value)}
                  placeholder="Incident resolved"
                />
                <div className="dlg-actions">
                  <Dialog.Close className="btn btn-sm-h">Cancel</Dialog.Close>
                  <button type="submit" className="btn-primary btn-sm-h" disabled={props.busy}>
                    {props.busy ? 'Resuming' : 'Resume automation'}
                  </button>
                </div>
              </form>
            )}
          </div>
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

export function DiffDialog(props: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  runName: string;
  diff: string | null;
  diffError?: string | null;
  onRetryDiff?: () => void;
  artifactId?: string | null;
}) {
  useDialogFocusRestore(props.open);
  const parsed = props.diff ? parseUnifiedDiff(props.diff, null) : null;
  return (
    <Dialog.Root open={props.open} onOpenChange={props.onOpenChange}>
      <Dialog.Portal>
        <Dialog.Backdrop className="dlg-backdrop" />
        <Dialog.Popup className="dlg dlg-diff" aria-modal="true">
          <div className="dlg-head">
            <div className="dlg-head-l">
              <Dialog.Title className="dlg-title mono">{props.runName} diff</Dialog.Title>
              {parsed ? (
                <span className="mono muted caption">
                  {parsed.files.length} {parsed.files.length === 1 ? 'file' : 'files'}, +{parsed.totalAdds} -{parsed.totalDels} ({parsed.totalLines} lines)
                </span>
              ) : null}
            </div>
            <div className="dlg-head-r">
              {props.artifactId ? (
                <a
                  className="btn btn-sm"
                  href={`/api/v1/artifacts/${encodeURIComponent(props.artifactId)}`}
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  Raw artifact
                </a>
              ) : null}
              {props.diff ? <Copy text={props.diff} label="diff" /> : null}
              <Dialog.Close className="icon-btn" aria-label="Close expanded diff">
                <CloseIcon />
              </Dialog.Close>
            </div>
          </div>
          <div className="dlg-diff-body mono" tabIndex={0} role="region" aria-label="Full diff">
            {props.diffError ? (
              <div className="failure-block" role="alert">
                <h3>Could not load diff</h3>
                <p>{props.diffError}</p>
                {props.onRetryDiff ? (
                  <button type="button" className="btn btn-sm mt-2" onClick={props.onRetryDiff}>
                    Retry
                  </button>
                ) : null}
              </div>
            ) : parsed ? (
              <>
                {parsed.files.map((f) => (
                  <div key={f.path} className="diff-file">
                    <div className="diff-file-head">
                      <span className="file">{f.path}</span>
                      <span className="nw">
                        +{f.adds} -{f.dels}
                      </span>
                    </div>
                    {f.lines.map((l, idx) => (
                      <div key={idx} className={`dl dl-num ${l.kind !== 'ctx' ? l.kind : ''}`}>
                        <span className="ln">{l.oldNum ?? ''}</span>
                        <span className="ln">{l.newNum ?? ''}</span>
                        <span className="sg">{l.sign}</span>
                        <span className="tx">{l.body}</span>
                      </div>
                    ))}
                  </div>
                ))}
              </>
            ) : (
              <div className="empty">No diff available.</div>
            )}
          </div>
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

const SHORTCUTS: [string, string][] = [
  ['Cmd/Ctrl K', 'Open command palette'],
  ['/', 'Focus search filter on the current view'],
  ['j / k', 'Select next or previous run'],
  ['1 / 2 / 3', 'Switch inspector tab (Change, Evidence, Trace)'],
  ['x', 'Expand proposed diff'],
  ['A', 'Arm approve, press A or Enter again to confirm'],
  ['R', 'Open inline reject reason field'],
  ['Esc', 'Disarm approval, close sheet or dialog'],
  ['?', 'Show keyboard shortcuts'],
];

export function ShortcutDialog(props: { open: boolean; onOpenChange: (open: boolean) => void }) {
  useDialogFocusRestore(props.open);
  return (
    <Dialog.Root open={props.open} onOpenChange={props.onOpenChange}>
      <Dialog.Portal>
        <Dialog.Backdrop className="dlg-backdrop" />
        <Dialog.Popup className="dlg dlg-sm" aria-modal="true">
          <div className="dlg-head">
            <Dialog.Title className="dlg-title">Keyboard shortcuts</Dialog.Title>
            <Dialog.Close className="icon-btn" aria-label="Close shortcuts">
              <CloseIcon />
            </Dialog.Close>
          </div>
          <div className="dlg-body">
            <dl className="shortcut-list">
              {SHORTCUTS.map(([k, desc]) => (
                <div key={k} className="shortcut-row">
                  <dt>
                    <span className="kbd">{k}</span>
                  </dt>
                  <dd>{desc}</dd>
                </div>
              ))}
            </dl>
          </div>
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

export interface QuarantineDialogTarget {
  namespace?: string;
  repo: string;
  packageName: string;
  version: string;
  locked?: boolean;
}

const QUARANTINE_TTLS = [
  { value: '', label: 'No expiry (manual hold)' },
  { value: '24h', label: '24 hours' },
  { value: '72h', label: '3 days (72h)' },
  { value: '168h', label: '7 days (168h)' },
  { value: '720h', label: '30 days (720h)' },
];

export function QuarantineDialog(props: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  target: QuarantineDialogTarget | null;
  busy: boolean;
  onSubmit: (req: UpgradeQuarantineRequest) => Promise<void>;
}) {
  useDialogFocusRestore(props.open);
  const [repo, setRepo] = useState('');
  const [packageName, setPackageName] = useState('');
  const [version, setVersion] = useState('');
  const [reason, setReason] = useState('');
  const [ttl, setTtl] = useState('168h');
  const [submitted, setSubmitted] = useState(false);

  useEffect(() => {
    if (props.open) {
      setRepo(props.target?.repo ?? '');
      setPackageName(props.target?.packageName ?? '');
      setVersion(props.target?.version ?? '');
      setReason('');
      setTtl('168h');
      setSubmitted(false);
    }
  }, [props.open, props.target]);

  const locked = Boolean(props.target?.locked);
  const repoErr = submitted && !locked && repo.trim().length === 0;
  const pkgErr = submitted && !locked && packageName.trim().length === 0;
  const verErr = submitted && !locked && version.trim().length === 0;
  const canSubmit = !props.busy && repo.trim().length > 0 && packageName.trim().length > 0 && version.trim().length > 0;

  return (
    <Dialog.Root open={props.open} onOpenChange={props.onOpenChange}>
      <Dialog.Portal>
        <Dialog.Backdrop className="dlg-backdrop" />
        <Dialog.Popup className="dlg" aria-modal="true">
          <div className="dlg-head">
            <Dialog.Title className="dlg-title">Quarantine version</Dialog.Title>
            <Dialog.Close className="icon-btn" aria-label="Close quarantine dialog">
              <CloseIcon />
            </Dialog.Close>
          </div>
          <div className="dlg-body">
            <form
              noValidate
              onSubmit={(e) => {
                e.preventDefault();
                setSubmitted(true);
                if (!canSubmit) return;
                void props.onSubmit({
                  namespace: props.target?.namespace || undefined,
                  repo: repo.trim(),
                  packageName: packageName.trim(),
                  version: version.trim(),
                  reason: reason.trim() || undefined,
                  ttl: ttl || undefined,
                });
              }}
            >
              <p className="dlg-desc">
                Block this package version from automatic upgrade runs until expiry or manual removal.
              </p>

              {locked ? (
                <div className="upg-dlg-summary">
                  <div className="kv">
                    <span className="k">Package</span>
                    <span className="v mono">{packageName}</span>
                    <span className="k">Version</span>
                    <span className="v mono">{version}</span>
                    <span className="k">Repository</span>
                    <span className="v mono">{repo}</span>
                  </div>
                </div>
              ) : (
                <div className="upg-dlg-fields">
                  <div>
                    <label className="field-label" htmlFor="q-repo">
                      Repository (required)
                    </label>
                    <input
                      id="q-repo"
                      autoFocus
                      className="text-input mono"
                      value={repo}
                      onChange={(e) => setRepo(e.target.value)}
                      placeholder="acme/platform-gitops"
                      aria-invalid={repoErr || undefined}
                      aria-describedby={repoErr ? 'q-repo-err' : undefined}
                      required
                    />
                    {repoErr ? (
                      <p id="q-repo-err" className="field-error" role="alert">
                        Repository is required.
                      </p>
                    ) : null}
                  </div>
                  <div>
                    <label className="field-label" htmlFor="q-pkg">
                      Package name (required)
                    </label>
                    <input
                      id="q-pkg"
                      className="text-input mono"
                      value={packageName}
                      onChange={(e) => setPackageName(e.target.value)}
                      placeholder="cert-manager"
                      aria-invalid={pkgErr || undefined}
                      aria-describedby={pkgErr ? 'q-pkg-err' : undefined}
                      required
                    />
                    {pkgErr ? (
                      <p id="q-pkg-err" className="field-error" role="alert">
                        Package name is required.
                      </p>
                    ) : null}
                  </div>
                  <div>
                    <label className="field-label" htmlFor="q-ver">
                      Version (required)
                    </label>
                    <input
                      id="q-ver"
                      className="text-input mono"
                      value={version}
                      onChange={(e) => setVersion(e.target.value)}
                      placeholder="1.17.2"
                      aria-invalid={verErr || undefined}
                      aria-describedby={verErr ? 'q-ver-err' : undefined}
                      required
                    />
                    {verErr ? (
                      <p id="q-ver-err" className="field-error" role="alert">
                        Version is required.
                      </p>
                    ) : null}
                  </div>
                </div>
              )}

              <div className="upg-dlg-fields">
                <div>
                  <label className="field-label" htmlFor="q-reason">
                    Reason (optional)
                  </label>
                  <input
                    id="q-reason"
                    autoFocus={locked}
                    className="text-input"
                    value={reason}
                    onChange={(e) => setReason(e.target.value)}
                    placeholder="Regression observed in staging canary"
                  />
                </div>
                <div>
                  <label className="field-label" htmlFor="q-ttl">
                    Duration
                  </label>
                  <select
                    id="q-ttl"
                    className="text-input"
                    value={ttl}
                    onChange={(e) => setTtl(e.target.value)}
                  >
                    {QUARANTINE_TTLS.map((opt) => (
                      <option key={opt.value} value={opt.value}>
                        {opt.label}
                      </option>
                    ))}
                  </select>
                </div>
              </div>

              <div className="dlg-actions">
                <Dialog.Close className="btn btn-sm-h">Cancel</Dialog.Close>
                <button type="submit" className="btn-primary btn-sm-h" disabled={!canSubmit}>
                  {props.busy ? 'Quarantining' : 'Quarantine version'}
                </button>
              </div>
            </form>
          </div>
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

export interface ConfirmActionRequest {
  title: string;
  summary: string;
  confirmLabel: string;
  busyLabel: string;
  tone?: 'primary' | 'danger';
  details: { label: string; value: string; mono?: boolean }[];
  onConfirm: () => Promise<void>;
}

export function ConfirmActionDialog(props: {
  request: ConfirmActionRequest | null;
  busy: boolean;
  onClose: () => void;
  onConfirm: () => void;
}) {
  const open = props.request !== null;
  useDialogFocusRestore(open);

  return (
    <Dialog.Root
      open={open}
      onOpenChange={(next) => {
        if (!next && !props.busy) props.onClose();
      }}
    >
      <Dialog.Portal>
        <Dialog.Backdrop className="dlg-backdrop" />
        <Dialog.Popup className="dlg" aria-modal="true">
          <div className="dlg-head">
            <Dialog.Title className="dlg-title">{props.request?.title ?? 'Confirm action'}</Dialog.Title>
            <button
              type="button"
              className="icon-btn"
              onClick={props.onClose}
              disabled={props.busy}
              aria-label="Close dialog"
            >
              <CloseIcon />
            </button>
          </div>
          {props.request ? (
            <>
              <div className="dlg-body">
                <p className="ink2">{props.request.summary}</p>
                {props.request.details.length > 0 ? (
                  <div className="kv mt-3">
                    {props.request.details.map((item) => (
                      <div key={item.label} className="contents">
                        <span className="k">{item.label}</span>
                        <span className={item.mono ? 'v mono' : 'v'}>{item.value}</span>
                      </div>
                    ))}
                  </div>
                ) : null}
              </div>
              <div className="dlg-foot">
                <button type="button" className="btn" onClick={props.onClose} disabled={props.busy}>
                  Cancel
                </button>
                <button
                  type="button"
                  className={props.request.tone === 'danger' ? 'btn-danger-solid' : 'btn-primary'}
                  disabled={props.busy}
                  onClick={props.onConfirm}
                >
                  {props.busy ? props.request.busyLabel : props.request.confirmLabel}
                </button>
              </div>
            </>
          ) : null}
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

export interface NavGroup {
  label: string;
  items: { key: ViewKey; label: string }[];
}

export function MobileNavDrawer(props: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  groups: NavGroup[];
  view: ViewKey;
  waitingCount: number;
  onSelectView: (v: ViewKey) => void;
  autonomyPaused: boolean;
  pauseAction: string;
  onOpenPause: () => void;
  subject: string;
  theme: 'light' | 'dark';
  onToggleTheme: () => void;
  version: string;
  footerExtra?: ReactNode;
}) {
  useDialogFocusRestore(props.open);
  return (
    <Dialog.Root open={props.open} onOpenChange={props.onOpenChange}>
      <Dialog.Portal>
        <Dialog.Backdrop className="dlg-backdrop" />
        <Dialog.Popup className="drawer" aria-modal="true">
          <div className="drawer-head">
            <Dialog.Title className="brand-name">
              <BrandMark />
              <span>Proba</span>
            </Dialog.Title>
            <Dialog.Close className="icon-btn" aria-label="Close navigation menu">
              <CloseIcon />
            </Dialog.Close>
          </div>
          <nav className="drawer-nav" aria-label="Views">
            {props.groups.map((g) => (
              <div key={g.label} className="nav-group">
                <div className="nav-label">{g.label}</div>
                <div className="nav">
                  {g.items.map((item) => (
                    <a
                      key={item.key}
                      href={`#/${item.key}`}
                      aria-current={item.key === props.view ? 'page' : undefined}
                      onClick={(e) => {
                        e.preventDefault();
                        props.onOpenChange(false);
                        props.onSelectView(item.key);
                      }}
                    >
                      <span className="nav-item-l">
                        <NavIcon view={item.key} />
                        <span>{item.label}</span>
                      </span>
                      {item.key === 'runs' && props.waitingCount > 0 ? (
                        <span className="nav-count mono" aria-label={`${props.waitingCount} awaiting approval`}>
                          {props.waitingCount}
                        </span>
                      ) : null}
                    </a>
                  ))}
                </div>
              </div>
            ))}
          </nav>
          <div className="drawer-foot">
            <button
              type="button"
              className={`autonomy-btn${props.autonomyPaused ? ' paused' : ''}`}
              onClick={() => {
                props.onOpenChange(false);
                props.onOpenPause();
              }}
            >
              {props.pauseAction}
            </button>
            <div className="rail-meta">
              <span className="rail-subject" data-allow-clip title={props.subject}>
                {props.subject}
              </span>
              <div className="rail-meta-r">
                <button
                  type="button"
                  className="icon-btn"
                  aria-label={`Switch to ${props.theme === 'dark' ? 'light' : 'dark'} theme`}
                  onClick={props.onToggleTheme}
                >
                  {props.theme === 'dark' ? <SunIcon /> : <MoonIcon />}
                </button>
                <span className="mono muted caption">{props.version}</span>
              </div>
            </div>
            {props.footerExtra}
          </div>
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
