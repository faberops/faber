export function ErrorState(props: {
  title?: string;
  message: string;
  onRetry?: () => void;
  retryLabel?: string;
}) {
  return (
    <div className="error-panel" role="alert">
      <strong>{props.title ?? 'Cannot reach the Faber controller'}</strong>
      <p>{props.message}</p>
      {props.onRetry ? (
        <button type="button" className="btn" onClick={props.onRetry}>
          {props.retryLabel ?? 'Retry now'}
        </button>
      ) : null}
    </div>
  );
}
