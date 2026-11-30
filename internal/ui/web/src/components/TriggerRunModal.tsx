import { useEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent } from 'react';
import { APIError, triggerPolicyRun } from '../api';
import { useDialogA11y } from '../hooks/useDialogA11y';
import type {
  JSONSchemaObject,
  JSONSchemaProperty,
  PolicyView,
  TriggerRunResponse,
} from '../types';
import { IconClose } from './Icons';

interface TriggerRunModalProps {
  open: boolean;
  policies: PolicyView[];
  policiesLoading: boolean;
  policiesError?: string | null;
  onRetryPolicies?: () => void;
  initialPolicyName?: string;
  initialNamespace?: string;
  initialDryRun?: boolean;
  onClose: () => void;
  onStarted: (res: TriggerRunResponse) => void;
}

type InputMode = 'form' | 'json';

function parseInputSchema(raw: unknown): JSONSchemaObject | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    return null;
  }
  const obj = raw as JSONSchemaObject;
  if (!obj.properties || typeof obj.properties !== 'object') {
    return null;
  }
  return obj;
}

function primaryPropertyType(prop: JSONSchemaProperty): string {
  if (Array.isArray(prop.type)) {
    const nonNull = prop.type.find((t) => t !== 'null');
    return nonNull ?? 'string';
  }
  return prop.type ?? 'string';
}

function buildDefaultsFromSchema(schema: JSONSchemaObject | null): Record<string, unknown> {
  if (!schema?.properties) return {};
  const defaults: Record<string, unknown> = {};
  for (const [key, prop] of Object.entries(schema.properties)) {
    if (prop.default !== undefined) {
      defaults[key] = prop.default;
    } else if (primaryPropertyType(prop) === 'boolean') {
      defaults[key] = false;
    } else if (Array.isArray(prop.enum) && prop.enum.length > 0 && schema.required?.includes(key)) {
      defaults[key] = prop.enum[0];
    }
  }
  return defaults;
}

function policyKey(p: PolicyView): string {
  return `${p.namespace}/${p.name}`;
}

export function TriggerRunModal({
  open,
  policies,
  policiesLoading,
  policiesError,
  onRetryPolicies,
  initialPolicyName,
  initialNamespace,
  initialDryRun = true,
  onClose,
  onStarted,
}: TriggerRunModalProps) {
  const [selectedKey, setSelectedKey] = useState('');
  const [dryRun, setDryRun] = useState(initialDryRun);
  const [dedupeKey, setDedupeKey] = useState('');
  const [inputMode, setInputMode] = useState<InputMode>('form');
  const [formValues, setFormValues] = useState<Record<string, unknown>>({});
  const [rawJSON, setRawJSON] = useState('{}');
  const [jsonSyntaxError, setJsonSyntaxError] = useState<string | null>(null);
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  const dialogRef = useRef<HTMLDivElement | null>(null);
  const policySelectRef = useRef<HTMLSelectElement | null>(null);
  const closeBtnRef = useRef<HTMLButtonElement | null>(null);
  const formTabRef = useRef<HTMLButtonElement | null>(null);
  const jsonTabRef = useRef<HTMLButtonElement | null>(null);
  const wasOpenRef = useRef(false);

  useDialogA11y({
    open,
    dialogRef,
    initialFocusRef: policySelectRef,
    disableClose: submitting,
    onClose,
  });

  const selectedPolicy = useMemo(
    () => policies.find((p) => policyKey(p) === selectedKey) ?? null,
    [policies, selectedKey],
  );

  const parsedSchema = useMemo(
    () => parseInputSchema(selectedPolicy?.spec.inputSchema),
    [selectedPolicy],
  );

  const schemaEntries = useMemo(
    () => (parsedSchema?.properties ? Object.entries(parsedSchema.properties) : []),
    [parsedSchema],
  );

  const requiredSet = useMemo(
    () => new Set(parsedSchema?.required ?? []),
    [parsedSchema],
  );

  const multiNamespace = useMemo(
    () => new Set(policies.map((p) => p.namespace)).size > 1,
    [policies],
  );

  useEffect(() => {
    if (!open) {
      wasOpenRef.current = false;
      return;
    }

    const justOpened = !wasOpenRef.current;
    wasOpenRef.current = true;

    if (!justOpened && selectedKey) {
      return;
    }

    if (justOpened) {
      setDryRun(initialDryRun);
      setDedupeKey('');
      setSubmitError(null);
      setJsonSyntaxError(null);
      setFieldErrors({});
    }

    let chosen: PolicyView | undefined;
    if (initialPolicyName) {
      chosen = policies.find(
        (p) =>
          p.name === initialPolicyName &&
          (!initialNamespace || p.namespace === initialNamespace),
      );
    }
    if (!chosen && policies.length > 0) {
      chosen = policies[0];
    }
    if (chosen) {
      setSelectedKey(policyKey(chosen));
      const schema = parseInputSchema(chosen.spec.inputSchema);
      const defaults = buildDefaultsFromSchema(schema);
      setFormValues(defaults);
      setRawJSON(JSON.stringify(defaults, null, 2));
      setInputMode(schema && Object.keys(schema.properties ?? {}).length > 0 ? 'form' : 'json');
    } else if (justOpened) {
      setSelectedKey('');
      setFormValues({});
      setRawJSON('{}');
      setInputMode('json');
    }
  }, [open, initialPolicyName, initialNamespace, initialDryRun, policies, selectedKey]);

  if (!open) return null;

  const hasFieldErrors = Object.keys(fieldErrors).length > 0;

  const handleSelectPolicy = (nextKey: string) => {
    setSelectedKey(nextKey);
    setSubmitError(null);
    setJsonSyntaxError(null);
    setFieldErrors({});
    const nextPolicy = policies.find((p) => policyKey(p) === nextKey) ?? null;
    const schema = parseInputSchema(nextPolicy?.spec.inputSchema);
    const defaults = buildDefaultsFromSchema(schema);
    setFormValues(defaults);
    setRawJSON(JSON.stringify(defaults, null, 2));
    setInputMode(schema && Object.keys(schema.properties ?? {}).length > 0 ? 'form' : 'json');
  };

  const handleInputModeKeyDown = (e: KeyboardEvent<HTMLButtonElement>) => {
    if (e.key === 'ArrowRight' || e.key === 'ArrowLeft' || e.key === 'Home' || e.key === 'End') {
      e.preventDefault();
      const next: InputMode =
        e.key === 'Home'
          ? 'form'
          : e.key === 'End'
            ? 'json'
            : inputMode === 'form'
              ? 'json'
              : 'form';
      setInputMode(next);
      (next === 'form' ? formTabRef : jsonTabRef).current?.focus();
    }
  };

  const updateFormField = (name: string, value: unknown) => {
    setFormValues((prev) => {
      const next = { ...prev };
      if (value === undefined || value === '') {
        delete next[name];
      } else {
        next[name] = value;
      }
      setRawJSON(JSON.stringify(next, null, 2));
      setJsonSyntaxError(null);
      return next;
    });
  };

  const handleRawJSONChange = (nextText: string) => {
    setRawJSON(nextText);
    const trimmed = nextText.trim();
    if (!trimmed) {
      setJsonSyntaxError(null);
      setFormValues({});
      return;
    }
    try {
      const parsed = JSON.parse(trimmed) as unknown;
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        setFormValues(parsed as Record<string, unknown>);
      }
      setJsonSyntaxError(null);
    } catch (err) {
      setJsonSyntaxError(err instanceof Error ? err.message : 'Invalid JSON syntax');
    }
  };

  const handleFormatJSON = () => {
    const trimmed = rawJSON.trim();
    if (!trimmed) {
      setRawJSON('{}');
      setJsonSyntaxError(null);
      return;
    }
    try {
      const parsed = JSON.parse(trimmed) as unknown;
      setRawJSON(JSON.stringify(parsed, null, 2));
      setJsonSyntaxError(null);
    } catch (err) {
      setJsonSyntaxError(err instanceof Error ? err.message : 'Invalid JSON syntax');
    }
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!selectedPolicy || submitting) return;

    setSubmitError(null);

    let inputPayload: unknown = undefined;
    const trimmedJSON = rawJSON.trim();
    if (trimmedJSON.length > 0) {
      try {
        inputPayload = JSON.parse(trimmedJSON) as unknown;
      } catch (err) {
        setJsonSyntaxError(err instanceof Error ? err.message : 'Invalid JSON syntax');
        setInputMode('json');
        return;
      }
    }

    setSubmitting(true);
    try {
      const res = await triggerPolicyRun(selectedPolicy.name, {
        namespace: selectedPolicy.namespace,
        input: inputPayload,
        dryRun,
        dedupeKey: dedupeKey.trim() || undefined,
      });
      onStarted(res);
    } catch (err) {
      if (err instanceof APIError) {
        setSubmitError(err.message);
      } else {
        setSubmitError(err instanceof Error ? err.message : 'Failed to trigger run');
      }
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div
      className="modal-backdrop"
      role="presentation"
      onClick={() => {
        if (!submitting) onClose();
      }}
    >
      <div
        ref={dialogRef}
        className="modal-dialog"
        role="dialog"
        aria-modal="true"
        aria-labelledby="trigger-run-modal-title"
        tabIndex={-1}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <div className="stack-xs">
            <h2 id="trigger-run-modal-title">Run policy</h2>
            <p className="meta">
              Interactive runs skip settleWindow and open directly in live inspection.
            </p>
          </div>
          <button
            ref={closeBtnRef}
            type="button"
            className="modal-close"
            onClick={onClose}
            disabled={submitting}
            aria-label="Close modal"
          >
            <IconClose size={16} className="icon" />
          </button>
        </div>

        <form className="modal-form" onSubmit={(e) => void handleSubmit(e)}>
          <div className="modal-body stack-md">
          {policiesLoading && policies.length === 0 ? (
            <p className="empty-copy" role="status">Loading cluster policies.</p>
          ) : policiesError && policies.length === 0 ? (
            <div className="callout callout-error" role="alert">
              <div className="spread">
                <span className="body-sm">Failed to load policies: {policiesError}</span>
                {onRetryPolicies && (
                  <button type="button" className="btn sm" onClick={onRetryPolicies}>
                    Retry
                  </button>
                )}
              </div>
            </div>
          ) : policies.length === 0 ? (
            <div className="callout callout-error" role="alert">
              <div className="spread">
                <span className="body-sm">
                  No MaintenancePolicy resources are currently available to trigger.
                </span>
                {onRetryPolicies && (
                  <button type="button" className="btn sm" onClick={onRetryPolicies}>
                    Retry
                  </button>
                )}
              </div>
            </div>
          ) : (
            <>
              <div className="modal-grid">
                <label className="form-field">
                  <span className="form-label">Policy</span>
                  <select
                    ref={policySelectRef}
                    value={selectedKey}
                    onChange={(e) => handleSelectPolicy(e.target.value)}
                    disabled={submitting}
                  >
                    {policies.map((p) => (
                      <option key={policyKey(p)} value={policyKey(p)}>
                        {multiNamespace ? `${p.namespace}/${p.name}` : p.name}
                        {p.spec.tools?.sandbox?.enabled ? ' (Tier 1)' : ' (Tier 0)'}
                        {p.spec.suspended ? ' [Suspended]' : ''}
                      </option>
                    ))}
                  </select>
                </label>

                <label className="form-field">
                  <span className="form-label">Dedupe key (optional)</span>
                  <input
                    type="text"
                    value={dedupeKey}
                    onChange={(e) => setDedupeKey(e.target.value)}
                    placeholder={
                      selectedPolicy?.spec.policy?.dedupeKey
                        ? selectedPolicy.spec.policy.dedupeKey
                        : 'Optional deduplication key'
                    }
                    disabled={submitting}
                  />
                </label>
              </div>

              {selectedPolicy && (() => {
                const effModel =
                  selectedPolicy.effectiveModel?.primary ??
                  selectedPolicy.status.effectiveModel ??
                  selectedPolicy.spec.model?.primary ??
                  'unset';
                const effVerifier =
                  selectedPolicy.effectiveModel?.verifier ??
                  selectedPolicy.status.effectiveVerifier ??
                  (selectedPolicy.spec.model?.disableVerifier
                    ? undefined
                    : selectedPolicy.spec.model?.verifier);
                return (
                  <div className="meta meta-pairs mono">
                    <span>repo {selectedPolicy.spec.repositoryRef?.name || 'cluster-only'}</span>
                    <span>model {effModel}</span>
                    {effVerifier && <span>verifier {effVerifier}</span>}
                    {selectedPolicy.spec.suspended && (
                      <span className="text-waiting">auto-triggers paused, manual run allowed</span>
                    )}
                  </div>
                );
              })()}

              <div className="stack-xs">
                <span className="form-label">Execution mode</span>
                <div className="segmented" role="group" aria-label="Execution mode">
                  <button
                    type="button"
                    className="seg-btn"
                    aria-pressed={dryRun}
                    onClick={() => setDryRun(true)}
                    disabled={submitting}
                  >
                    Dry run
                  </button>
                  <button
                    type="button"
                    className="seg-btn"
                    aria-pressed={!dryRun}
                    onClick={() => setDryRun(false)}
                    disabled={submitting}
                  >
                    Live run
                  </button>
                </div>
                <div className={dryRun ? 'mode-note' : 'decision mode-note-live'}>
                  <p className="meta">
                    {dryRun
                      ? 'Runs investigation, sandbox validation, and diff gates without opening or updating a GitHub pull request.'
                      : 'Executes configured post-run routes and may open or update a signed GitHub pull request when gates and verifier pass.'}
                  </p>
                </div>
              </div>

              <div className="stack-xs">
                <div className="spread">
                  <span className="form-label">
                    Run input {schemaEntries.length > 0 ? '(policy schema)' : '(JSON)'}
                  </span>
                  <div className="row row-tight">
                    {schemaEntries.length > 0 && (
                      <div className="segmented" role="tablist" aria-label="Input editor mode">
                        <button
                          ref={formTabRef}
                          id="trigger-input-tab-form"
                          type="button"
                          role="tab"
                          aria-selected={inputMode === 'form'}
                          aria-controls="trigger-input-panel"
                          tabIndex={inputMode === 'form' ? 0 : -1}
                          className="seg-btn"
                          onClick={() => setInputMode('form')}
                          onKeyDown={handleInputModeKeyDown}
                        >
                          Form ({schemaEntries.length})
                        </button>
                        <button
                          ref={jsonTabRef}
                          id="trigger-input-tab-json"
                          type="button"
                          role="tab"
                          aria-selected={inputMode === 'json'}
                          aria-controls="trigger-input-panel"
                          tabIndex={inputMode === 'json' ? 0 : -1}
                          className="seg-btn"
                          onClick={() => setInputMode('json')}
                          onKeyDown={handleInputModeKeyDown}
                        >
                          Raw JSON
                        </button>
                      </div>
                    )}
                    {inputMode === 'json' && (
                      <button
                        type="button"
                        className="btn quiet sm"
                        onClick={handleFormatJSON}
                        disabled={submitting}
                      >
                        Format JSON
                      </button>
                    )}
                  </div>
                </div>

                {inputMode === 'form' && schemaEntries.length > 0 ? (
                  <div
                    id="trigger-input-panel"
                    role="tabpanel"
                    aria-labelledby="trigger-input-tab-form"
                    className="schema-grid"
                  >
                    {schemaEntries.map(([fieldName, prop]) => {
                      const propType = primaryPropertyType(prop);
                      const isReq = requiredSet.has(fieldName);
                      const currentVal = formValues[fieldName];
                      const safeId = `trigger-field-${fieldName.replace(/[^a-zA-Z0-9_-]/g, '_')}`;
                      const descId = prop.description ? `${safeId}-desc` : undefined;
                      const fieldErr = fieldErrors[fieldName];
                      const errId = fieldErr ? `${safeId}-err` : undefined;
                      const describedBy = [descId, errId].filter(Boolean).join(' ') || undefined;

                      if (propType === 'boolean') {
                        return (
                          <label key={fieldName} className="checkbox-row">
                            <input
                              type="checkbox"
                              checked={Boolean(currentVal)}
                              onChange={(e) => updateFormField(fieldName, e.target.checked)}
                              aria-describedby={descId}
                              disabled={submitting}
                            />
                            <span className="stack-xs">
                              <span className="mono body-xs">
                                {fieldName}
                                {isReq && <span className="text-blocked"> *</span>}
                              </span>
                              {prop.description && (
                                <span id={descId} className="meta">
                                  {prop.description}
                                </span>
                              )}
                            </span>
                          </label>
                        );
                      }

                      if (Array.isArray(prop.enum) && prop.enum.length > 0) {
                        return (
                          <label key={fieldName} className="form-field">
                            <span className="form-label mono">
                              {fieldName}
                              {isReq && <span className="text-blocked"> *</span>}
                            </span>
                            <select
                              value={currentVal === undefined ? '' : String(currentVal)}
                              onChange={(e) => {
                                const raw = e.target.value;
                                if (!raw) {
                                  updateFormField(fieldName, undefined);
                                  return;
                                }
                                const matched = prop.enum!.find((v) => String(v) === raw);
                                updateFormField(fieldName, matched ?? raw);
                              }}
                              aria-describedby={descId}
                              required={isReq}
                              disabled={submitting}
                            >
                              {!isReq && <option value="">Select value</option>}
                              {prop.enum.map((opt) => (
                                <option key={String(opt)} value={String(opt)}>
                                  {String(opt)}
                                </option>
                              ))}
                            </select>
                            {prop.description && (
                              <span id={descId} className="meta">
                                {prop.description}
                              </span>
                            )}
                          </label>
                        );
                      }

                      if (propType === 'integer' || propType === 'number') {
                        return (
                          <label key={fieldName} className="form-field">
                            <span className="form-label mono">
                              {fieldName}
                              {isReq && <span className="text-blocked"> *</span>}
                            </span>
                            <input
                              type="number"
                              step={propType === 'integer' ? 1 : 'any'}
                              min={prop.minimum}
                              max={prop.maximum}
                              value={currentVal === undefined ? '' : String(currentVal)}
                              onChange={(e) => {
                                const v = e.target.value;
                                if (v === '') {
                                  updateFormField(fieldName, undefined);
                                  return;
                                }
                                const parsedNum =
                                  propType === 'integer'
                                    ? Number.parseInt(v, 10)
                                    : Number.parseFloat(v);
                                if (!Number.isNaN(parsedNum)) {
                                  updateFormField(fieldName, parsedNum);
                                }
                              }}
                              aria-describedby={descId}
                              required={isReq}
                              disabled={submitting}
                            />
                            {prop.description && (
                              <span id={descId} className="meta">
                                {prop.description}
                              </span>
                            )}
                          </label>
                        );
                      }

                      if (propType === 'array' || propType === 'object') {
                        const serialized =
                          currentVal === undefined
                            ? ''
                            : typeof currentVal === 'string'
                              ? currentVal
                              : JSON.stringify(currentVal);
                        return (
                          <label key={fieldName} className="form-field">
                            <span className="form-label mono">
                              {fieldName}
                              {isReq && <span className="text-blocked"> *</span>}
                            </span>
                            <input
                              type="text"
                              className={`mono ${fieldErr ? 'input-invalid' : ''}`}
                              value={serialized}
                              placeholder={propType === 'array' ? '["item"]' : '{}'}
                              onChange={(e) => {
                                const text = e.target.value.trim();
                                if (!text) {
                                  setFieldErrors((prev) => {
                                    if (!(fieldName in prev)) return prev;
                                    const next = { ...prev };
                                    delete next[fieldName];
                                    return next;
                                  });
                                  updateFormField(fieldName, undefined);
                                  return;
                                }
                                try {
                                  const parsed = JSON.parse(text) as unknown;
                                  const validShape =
                                    propType === 'array'
                                      ? Array.isArray(parsed)
                                      : Boolean(parsed && typeof parsed === 'object' && !Array.isArray(parsed));
                                  if (!validShape) {
                                    setFieldErrors((prev) => ({
                                      ...prev,
                                      [fieldName]: `Expected JSON ${propType}`,
                                    }));
                                  } else {
                                    setFieldErrors((prev) => {
                                      if (!(fieldName in prev)) return prev;
                                      const next = { ...prev };
                                      delete next[fieldName];
                                      return next;
                                    });
                                  }
                                  updateFormField(fieldName, parsed);
                                } catch {
                                  setFieldErrors((prev) => ({
                                    ...prev,
                                    [fieldName]: `Enter valid JSON ${propType}`,
                                  }));
                                  updateFormField(fieldName, text);
                                }
                              }}
                              aria-invalid={Boolean(fieldErr)}
                              aria-describedby={describedBy}
                              required={isReq}
                              disabled={submitting}
                            />
                            {prop.description && (
                              <span id={descId} className="meta">
                                {prop.description}
                              </span>
                            )}
                            {fieldErr && (
                              <span id={errId} className="meta text-blocked" role="alert">
                                {fieldErr}
                              </span>
                            )}
                          </label>
                        );
                      }

                      return (
                        <label key={fieldName} className="form-field">
                          <span className="form-label mono">
                            {fieldName}
                            {isReq && <span className="text-blocked"> *</span>}
                          </span>
                          <input
                            type="text"
                            value={currentVal === undefined ? '' : String(currentVal)}
                            onChange={(e) => updateFormField(fieldName, e.target.value)}
                            placeholder={prop.description || `Enter ${fieldName}`}
                            aria-describedby={descId}
                            required={isReq}
                            disabled={submitting}
                          />
                          {prop.description && (
                            <span id={descId} className="meta">
                              {prop.description}
                            </span>
                          )}
                        </label>
                      );
                    })}
                  </div>
                ) : (
                  <div
                    id="trigger-input-panel"
                    role={schemaEntries.length > 0 ? 'tabpanel' : undefined}
                    aria-labelledby={schemaEntries.length > 0 ? 'trigger-input-tab-json' : undefined}
                    className="stack-xs"
                  >
                    <textarea
                      className={`json-editor mono ${jsonSyntaxError ? 'input-invalid' : ''}`}
                      rows={6}
                      value={rawJSON}
                      onChange={(e) => handleRawJSONChange(e.target.value)}
                      spellCheck={false}
                      disabled={submitting}
                      aria-label="Run input JSON"
                      aria-invalid={Boolean(jsonSyntaxError)}
                      aria-describedby="trigger-json-status"
                    />
                    <div className="spread meta mono">
                      {jsonSyntaxError ? (
                        <span id="trigger-json-status" className="text-blocked" role="alert">
                          Syntax error: {jsonSyntaxError}
                        </span>
                      ) : (
                        <span id="trigger-json-status" className="text-working" role="status">
                          Valid JSON
                        </span>
                      )}
                      <span>Synced with form</span>
                    </div>
                  </div>
                )}
              </div>

              {submitError && (
                <div className="callout callout-error" role="alert">
                  <span className="body-sm">{submitError}</span>
                </div>
              )}
            </>
          )}

          </div>

          <div className="modal-footer">
            <button type="button" className="btn quiet" onClick={onClose} disabled={submitting}>
              Cancel
            </button>
            <button
              type="submit"
              className="btn primary"
              disabled={
                submitting ||
                !selectedPolicy ||
                Boolean(jsonSyntaxError) ||
                (inputMode === 'form' && hasFieldErrors)
              }
            >
              {submitting ? 'Starting' : dryRun ? 'Start dry run' : 'Start live run'}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
