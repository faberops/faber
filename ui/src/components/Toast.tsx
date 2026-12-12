import { CloseIcon } from './Icons';

export interface ToastItem {
  id: number;
  tone: 'ok' | 'fail' | 'info';
  title: string;
  detail?: string;
  onRetry?: () => void;
}

export function ToastRegion(props: { toast: ToastItem | null; onDismiss: () => void }) {
  const t = props.toast;
  return (
    <div className="toast-region" aria-live="polite" aria-atomic="true">
      {t ? (
        <div className={`toast toast-${t.tone}`} role={t.tone === 'fail' ? 'alert' : 'status'}>
          <span className={`dot ${t.tone === 'ok' ? 'ok' : t.tone === 'fail' ? 'fail' : 'dim'}`} aria-hidden="true" />
          <div className="toast-text">
            <span className="toast-title">{t.title}</span>
            {t.detail ? <span className="toast-detail">{t.detail}</span> : null}
          </div>
          {t.onRetry ? (
            <button type="button" className="btn btn-sm" onClick={t.onRetry}>
              Retry
            </button>
          ) : null}
          <button type="button" className="icon-btn" aria-label="Dismiss notification" onClick={props.onDismiss}>
            <CloseIcon />
          </button>
        </div>
      ) : null}
    </div>
  );
}
