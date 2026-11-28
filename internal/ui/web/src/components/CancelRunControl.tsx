import { useState, type MouseEvent } from 'react';
import { isActivePhase } from '../api';

export function CancelRunControl({
  runId,
  phase,
  compact = false,
  onCancel,
}: {
  runId: string;
  phase?: string;
  compact?: boolean;
  onCancel: (runId: string) => Promise<void>;
}) {
  const [confirming, setConfirming] = useState(false);
  const [submitting, setSubmitting] = useState(false);

  if (!isActivePhase(phase)) {
    return null;
  }

  const stop = (e: MouseEvent) => {
    e.stopPropagation();
  };

  const handleConfirm = async (e: MouseEvent) => {
    e.stopPropagation();
    if (submitting) return;
    setSubmitting(true);
    try {
      await onCancel(runId);
      setConfirming(false);
    } finally {
      setSubmitting(false);
    }
  };

  if (confirming) {
    return (
      <span className="cancel-confirm-group" onClick={stop}>
        <button
          type="button"
          className="btn btn-danger btn-xs"
          disabled={submitting}
          onClick={(e) => void handleConfirm(e)}
        >
          {submitting ? 'Cancelling' : 'Confirm Cancel'}
        </button>
        <button
          type="button"
          className="btn btn-ghost btn-xs"
          disabled={submitting}
          onClick={(e) => {
            e.stopPropagation();
            setConfirming(false);
          }}
        >
          Keep Running
        </button>
      </span>
    );
  }

  return (
    <button
      type="button"
      className={`btn btn-danger-outline ${compact ? 'btn-xs' : 'btn-xs'}`}
      onClick={(e) => {
        e.stopPropagation();
        setConfirming(true);
      }}
    >
      Cancel Run
    </button>
  );
}
