import { ExternalLink } from 'lucide-react';
import type { ReactNode } from 'react';
import { safeHttpUrl } from '../lib/url';

interface SafeExternalLinkProps {
  url: string | null | undefined;
  label: ReactNode;
  className?: string;
}

/**
 * Renders an external URL as a new-tab link only when safeHttpUrl accepts it
 * (spec 7.2). Anything else renders as an inert span: no anchor, no href and
 * no click handler.
 */
export function SafeExternalLink({ url, label, className }: SafeExternalLinkProps) {
  const safeUrl = safeHttpUrl(url);
  if (safeUrl === null) {
    return <span className={className}>{label}</span>;
  }
  return (
    <a className={className} href={safeUrl} target="_blank" rel="noopener noreferrer">
      {label}
      <ExternalLink className="ml-1 inline h-3 w-3 shrink-0 align-baseline" aria-hidden="true" />
    </a>
  );
}
