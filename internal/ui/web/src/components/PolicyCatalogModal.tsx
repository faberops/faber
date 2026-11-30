import { useEffect, useRef, useState } from 'react';
import { copyToClipboard, fetchPresets, isAbortError } from '../api';
import { useDialogA11y } from '../hooks/useDialogA11y';
import type { PresetView } from '../types';
import { CopyButton } from './Badges';
import { IconClose } from './Icons';

export function PolicyCatalogModal({
  open,
  onClose,
  onCopied,
}: {
  open: boolean;
  onClose: () => void;
  onCopied: (label: string) => void;
}) {
  const [presets, setPresets] = useState<PresetView[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [selectedName, setSelectedName] = useState<string>('');
  const [showExpanded, setShowExpanded] = useState(false);

  const dialogRef = useRef<HTMLDivElement | null>(null);
  const closeBtnRef = useRef<HTMLButtonElement | null>(null);
  const reqSeqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  useDialogA11y({
    open,
    dialogRef,
    initialFocusRef: closeBtnRef,
    onClose,
  });

  useEffect(() => {
    if (!open) return;
    if (presets.length > 0) return;

    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    const seq = ++reqSeqRef.current;

    setLoading(true);
    setError(null);
    fetchPresets(controller.signal)
      .then((res) => {
        if (seq !== reqSeqRef.current || controller.signal.aborted) return;
        setPresets(res.items);
        if (res.items.length > 0) {
          setSelectedName((prev) => prev || res.items[0].name);
        }
      })
      .catch((err) => {
        if (seq !== reqSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
        setError(err instanceof Error ? err.message : 'Failed to load policy presets');
      })
      .finally(() => {
        if (seq === reqSeqRef.current) {
          setLoading(false);
        }
      });

    return () => {
      controller.abort();
    };
  }, [open, presets.length]);

  if (!open) return null;

  const activePreset =
    presets.find((p) => p.name === selectedName) ?? presets[0] ?? null;

  const handleCopyActiveYAML = async () => {
    if (!activePreset) return;
    const yaml = showExpanded ? activePreset.expandedYaml : activePreset.sampleYaml;
    const ok = await copyToClipboard(yaml);
    if (ok) {
      onCopied(`${activePreset.name} GitOps YAML`);
    }
  };

  return (
    <div className="modal-backdrop" role="presentation" onClick={onClose}>
      <div
        ref={dialogRef}
        className="modal-dialog modal-dialog-wide"
        role="dialog"
        aria-modal="true"
        aria-labelledby="policy-catalog-title"
        tabIndex={-1}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <div className="stack-xs">
            <h2 id="policy-catalog-title">Policy catalog</h2>
            <p className="meta">
              Built-in MaintenancePolicy presets with required Helm RBAC and copyable GitOps YAML.
            </p>
          </div>
          <button
            ref={closeBtnRef}
            type="button"
            className="modal-close"
            onClick={onClose}
            aria-label="Close modal"
          >
            <IconClose size={16} className="icon" />
          </button>
        </div>

        <div className="modal-body stack-md">
          {error && (
            <div className="callout callout-error" role="alert">
              <span className="body-sm">{error}</span>
            </div>
          )}

          {loading && presets.length === 0 ? (
            <p className="meta">Loading built-in policy presets</p>
          ) : (
            <>
              <div className="catalog-list" role="listbox" aria-label="Built-in policy presets">
                {presets.map((preset) => {
                  const isSelected = activePreset?.name === preset.name;
                  return (
                    <div
                      key={preset.name}
                      className={`catalog-row ${isSelected ? 'is-selected' : ''}`}
                    >
                      <button
                        type="button"
                        role="option"
                        aria-selected={isSelected}
                        className="catalog-row-trigger"
                        onClick={() => {
                          setSelectedName(preset.name);
                          setShowExpanded(false);
                        }}
                      >
                        <div className="stack-xs min-w-0">
                          <div className="row row-snug">
                            <span className="label-xs-strong">{preset.title}</span>
                            <span className="meta mono">{preset.name}</span>
                            <span className="subtle-tag">
                              {preset.tier === 0 ? 'Tier 0' : 'Tier 1'}
                            </span>
                          </div>
                          <p className="meta">{preset.description}</p>
                        </div>
                      </button>
                    </div>
                  );
                })}
              </div>

              {activePreset && (
                <div className="stack-md catalog-detail">
                  <div className="spread">
                    <div className="stack-xs min-w-0">
                      <h3>{activePreset.title}</h3>
                      <div className="meta meta-pairs mono">
                        <span>preset: {activePreset.name}</span>
                        <span>
                          {activePreset.tier === 0 ? 'Tier 0 read-only' : 'Tier 1 sandbox'}
                        </span>
                        {activePreset.validationProfiles &&
                          activePreset.validationProfiles.length > 0 && (
                            <span>validators: {activePreset.validationProfiles.join(', ')}</span>
                          )}
                      </div>
                    </div>
                    <div className="row row-tight">
                      <button
                        type="button"
                        className="btn quiet sm"
                        onClick={() => setShowExpanded((v) => !v)}
                      >
                        {showExpanded ? 'Minimal YAML' : 'Expanded YAML'}
                      </button>
                      <button
                        type="button"
                        className="btn primary sm"
                        onClick={() => void handleCopyActiveYAML()}
                      >
                        Copy GitOps YAML
                      </button>
                    </div>
                  </div>

                  <pre className="code-block">
                    {showExpanded ? activePreset.expandedYaml : activePreset.sampleYaml}
                  </pre>

                  <div className="stack-xs">
                    <div className="spread">
                      <span className="eyebrow">Required Helm RBAC</span>
                      {activePreset.helmRbacValues && (
                        <CopyButton
                          text={activePreset.helmRbacValues}
                          label="Copy RBAC"
                          onCopied={onCopied}
                        />
                      )}
                    </div>
                    {activePreset.helmRbacValues ? (
                      <pre className="code-block">{activePreset.helmRbacValues}</pre>
                    ) : (
                      <p className="meta">
                        No extra ClusterRole rules required beyond the default Helm chart RBAC.
                      </p>
                    )}
                  </div>
                </div>
              )}
            </>
          )}
        </div>
      </div>
    </div>
  );
}
