import { useEffect, useRef, useState, type FormEvent } from 'react';
import { useDialogA11y } from '../hooks/useDialogA11y';
import { IconClose } from './Icons';

export function SystemPauseModal({
  open,
  submitting,
  error,
  onClose,
  onConfirmPause,
}: {
  open: boolean;
  submitting: boolean;
  error: string | null;
  onClose: () => void;
  onConfirmPause: (reason: string) => Promise<void>;
}) {
  const [reason, setReason] = useState('');
  const dialogRef = useRef<HTMLDivElement | null>(null);
  const inputRef = useRef<HTMLInputElement | null>(null);

  useDialogA11y({
    open,
    dialogRef,
    initialFocusRef: inputRef,
    disableClose: submitting,
    onClose,
  });

  useEffect(() => {
    if (open) {
      setReason('');
    }
  }, [open]);

  if (!open) return null;

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (submitting) return;
    await onConfirmPause(reason.trim());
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
        aria-labelledby="pause-modal-title"
        tabIndex={-1}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <div className="stack-xs">
            <h2 id="pause-modal-title">Pause automation</h2>
            <p className="meta">
              Suspends all new remediation actions across watched namespaces until resumed.
            </p>
          </div>
          <button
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
            <label className="form-field">
              <span className="form-label">Reason (optional)</span>
              <input
                ref={inputRef}
                type="text"
                placeholder="Maintenance window or incident investigation"
                value={reason}
                onChange={(e) => setReason(e.target.value)}
                disabled={submitting}
                maxLength={256}
              />
            </label>

            {error && (
              <div className="callout callout-error" role="alert">
                <span className="body-sm">{error}</span>
              </div>
            )}
          </div>

          <div className="modal-footer">
            <button type="button" className="btn quiet" onClick={onClose} disabled={submitting}>
              Cancel
            </button>
            <button type="submit" className="btn primary" disabled={submitting}>
              {submitting ? 'Pausing' : 'Pause automation'}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
