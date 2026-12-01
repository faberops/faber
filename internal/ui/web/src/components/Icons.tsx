import type { SVGProps } from 'react';

type IconProps = SVGProps<SVGSVGElement> & { size?: number };

function BaseIcon({ size = 15, className = 'icon', children, ...rest }: IconProps) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 16 16"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.5}
      strokeLinecap="round"
      strokeLinejoin="round"
      className={className}
      aria-hidden="true"
      {...rest}
    >
      {children}
    </svg>
  );
}

export function IconOverview(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <rect x="2" y="2" width="5" height="5" rx="1.2" />
      <rect x="9" y="2" width="5" height="5" rx="1.2" />
      <rect x="2" y="9" width="5" height="5" rx="1.2" />
      <rect x="9" y="9" width="5" height="5" rx="1.2" />
    </BaseIcon>
  );
}

export function IconRuns(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M2.5 4.5h11" />
      <path d="M2.5 8h11" />
      <path d="M2.5 11.5h7.5" />
    </BaseIcon>
  );
}

export function IconPolicies(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M8 1.8 13.2 4v3.8c0 3.1-2.1 5.3-5.2 6.4-3.1-1.1-5.2-3.3-5.2-6.4V4L8 1.8Z" />
      <path d="m5.8 8 1.5 1.5L10.3 6.5" />
    </BaseIcon>
  );
}

export function IconRepos(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <circle cx="5" cy="4" r="1.5" />
      <circle cx="5" cy="12" r="1.5" />
      <circle cx="11.5" cy="6" r="1.5" />
      <path d="M5 5.5v5" />
      <path d="M11.5 7.5c0 2-1.5 3-3.5 3H5" />
    </BaseIcon>
  );
}

export function IconSun(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <circle cx="8" cy="8" r="2.75" />
      <path d="M8 1.75v1.3M8 12.95v1.3M1.75 8h1.3M12.95 8h1.3M3.58 3.58l.92.92M11.5 11.5l.92.92M12.42 3.58l-.92.92M4.5 11.5l-.92.92" />
    </BaseIcon>
  );
}

export function IconMoon(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M13.2 9.9A5.4 5.4 0 0 1 6.1 2.8a5.5 5.5 0 1 0 7.1 7.1Z" />
    </BaseIcon>
  );
}

export function IconChevronDown(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="m4 6 4 4 4-4" />
    </BaseIcon>
  );
}

export function IconChevronLeft(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="m10 3.5-4.5 4.5L10 12.5" />
    </BaseIcon>
  );
}

export function IconCopy(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <rect x="5.5" y="5.5" width="8" height="8" rx="1.4" />
      <path d="M3.5 10.5h-.6a1.4 1.4 0 0 1-1.4-1.4V3.9a1.4 1.4 0 0 1 1.4-1.4h5.2a1.4 1.4 0 0 1 1.4 1.4v.6" />
    </BaseIcon>
  );
}

export function IconCheck(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="m3.5 8.5 3 3 6-6.5" />
    </BaseIcon>
  );
}

export function IconClose(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="m4 4 8 8M12 4l-8 8" />
    </BaseIcon>
  );
}

export function IconRefresh(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M13.2 7.5A5.3 5.3 0 1 1 11.8 4" />
      <path d="M12.2 1.8v2.7H9.5" />
    </BaseIcon>
  );
}

export function IconExternal(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M9.5 2.5h4v4" />
      <path d="M13.5 2.5 7.5 8.5" />
      <path d="M6.5 3.5H4a1.5 1.5 0 0 0-1.5 1.5v7A1.5 1.5 0 0 0 4 13.5h7a1.5 1.5 0 0 0 1.5-1.5V9.5" />
    </BaseIcon>
  );
}

export function IconDownload(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M8 2.5v8" />
      <path d="m4.8 7.5 3.2 3.2 3.2-3.2" />
      <path d="M2.5 13.5h11" />
    </BaseIcon>
  );
}

export function IconUser(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <circle cx="8" cy="5.5" r="2.5" />
      <path d="M3.2 13.5a4.8 4.8 0 0 1 9.6 0" />
    </BaseIcon>
  );
}

export function IconPause(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <rect x="3.5" y="3" width="3" height="10" rx="0.8" />
      <rect x="9.5" y="3" width="3" height="10" rx="0.8" />
    </BaseIcon>
  );
}

export function IconPlay(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M4.5 3.2 12.5 8l-8 4.8V3.2Z" />
    </BaseIcon>
  );
}

export function IconLock(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <rect x="3.2" y="7.2" width="9.6" height="6.3" rx="1.4" />
      <path d="M5.4 7.2V5.3a2.6 2.6 0 0 1 5.2 0v1.9" />
    </BaseIcon>
  );
}

export function IconPreCheck(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <circle cx="8" cy="8" r="5.8" />
      <path d="m5.5 8.1 1.7 1.7 3.4-3.6" />
    </BaseIcon>
  );
}

export function IconAction(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M9 1.8 3.6 8.8h4L7 14.2l5.4-7h-4L9 1.8Z" />
    </BaseIcon>
  );
}

export function IconClock(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <circle cx="8" cy="8" r="5.8" />
      <path d="M8 4.6V8l2.4 1.5" />
    </BaseIcon>
  );
}

export function IconLearning(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M2.5 3.5h4.2a1.8 1.8 0 0 1 1.3.6v9.2a1.6 1.6 0 0 0-1.3-.6H2.5V3.5Z" />
      <path d="M13.5 3.5H9.3a1.8 1.8 0 0 0-1.3.6v9.2a1.6 1.6 0 0 1 1.3-.6h4.2V3.5Z" />
    </BaseIcon>
  );
}

export function IconCorrelate(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <circle cx="4" cy="4" r="1.5" />
      <circle cx="4" cy="12" r="1.5" />
      <circle cx="12.5" cy="8" r="1.5" />
      <path d="M5.5 4.6 11 7.4" />
      <path d="M5.5 11.4 11 8.6" />
    </BaseIcon>
  );
}

export function IconFleet(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <circle cx="8" cy="8" r="2.1" />
      <circle cx="3.2" cy="3.5" r="1.3" />
      <circle cx="12.8" cy="3.5" r="1.3" />
      <circle cx="3.2" cy="12.5" r="1.3" />
      <circle cx="12.8" cy="12.5" r="1.3" />
      <path d="M4.2 4.5 6.4 6.5" />
      <path d="M11.8 4.5 9.6 6.5" />
      <path d="M4.2 11.5 6.4 9.5" />
      <path d="M11.8 11.5 9.6 9.5" />
    </BaseIcon>
  );
}

export function IconCluster(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <rect x="2.2" y="2.4" width="11.6" height="4.4" rx="1.2" />
      <rect x="2.2" y="9.2" width="11.6" height="4.4" rx="1.2" />
      <path d="M4.8 4.6h.01" />
      <path d="M4.8 11.4h.01" />
      <path d="M7.5 4.6h3.8" />
      <path d="M7.5 11.4h3.8" />
    </BaseIcon>
  );
}

export function IconCatalog(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <rect x="2.2" y="2.2" width="4.8" height="4.8" rx="1.1" />
      <rect x="9" y="2.2" width="4.8" height="4.8" rx="1.1" />
      <rect x="2.2" y="9" width="4.8" height="4.8" rx="1.1" />
      <rect x="9" y="9" width="4.8" height="4.8" rx="1.1" />
    </BaseIcon>
  );
}

export function IconSearch(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <circle cx="7.2" cy="7.2" r="4.5" />
      <path d="m10.6 10.6 3.1 3.1" />
    </BaseIcon>
  );
}

export function IconShield(props: IconProps) {
  return (
    <BaseIcon {...props}>
      <path d="M8 1.8 13.2 4v3.8c0 3.2-2.2 5.4-5.2 6.4-3-1-5.2-3.2-5.2-6.4V4L8 1.8Z" />
    </BaseIcon>
  );
}
