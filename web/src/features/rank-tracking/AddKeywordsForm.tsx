import { Loader2 } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import type { RankAddKeywordsResponse } from '../../lib/api';
import { plural, primaryButtonClass, secondaryButtonClass } from '../first-party/format';
import { rankErrorCopy } from './rankFormat';

interface AddKeywordsFormProps {
  pending: boolean;
  error: unknown;
  onAdd: (keywords: string[], matchCase: boolean) => Promise<RankAddKeywordsResponse>;
  onClose: () => void;
}

/** Bulk keyword entry with the match_case option. It never starts a check. */
export function AddKeywordsForm({ pending, error, onAdd, onClose }: AddKeywordsFormProps) {
  const [text, setText] = useState('');
  const [matchCase, setMatchCase] = useState(false);
  const [result, setResult] = useState<RankAddKeywordsResponse | null>(null);

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const keywords = text
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter((line) => line.length > 0);
    if (keywords.length === 0) {
      return;
    }
    try {
      const res = await onAdd(keywords, matchCase);
      setResult(res);
      setText('');
    } catch {
      // The mutation error renders below.
    }
  }

  return (
    <form
      aria-label="Add keywords"
      onSubmit={(e) => void handleSubmit(e)}
      className="space-y-3 rounded-lg border border-slate-200 bg-slate-50 p-4"
    >
      <div>
        <label htmlFor="rank-add-keywords" className="block text-xs font-medium text-slate-700">
          Keywords (one per line)
        </label>
        <textarea
          id="rank-add-keywords"
          rows={4}
          value={text}
          onChange={(e) => setText(e.target.value)}
          className="mt-1 block w-full rounded-lg border border-slate-300 bg-white px-2.5 py-1.5 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none"
        />
      </div>
      <label className="flex items-center gap-2 text-xs text-slate-700">
        <input type="checkbox" checked={matchCase} onChange={(e) => setMatchCase(e.target.checked)} />
        Match case (track exact capitalization separately)
      </label>
      <p className="text-[11px] text-slate-500">
        Adding keywords never starts a paid check. Use Check Now when you are ready.
      </p>
      {result && (
        <p data-testid="rank-add-result" role="status" className="text-xs text-emerald-700">
          Added {plural(result.added, 'keyword')}.
          {result.over_limit &&
            ` ${plural(result.over_limit.not_added, 'keyword')} not added: the tracker limit is ${result.over_limit.limit.toLocaleString('en-US')} keywords.`}
        </p>
      )}
      {error !== null && error !== undefined && (
        <p role="alert" className="text-xs text-red-700">
          {rankErrorCopy(error, 'keywords')}
        </p>
      )}
      <div className="flex justify-end gap-2">
        <button type="button" className={secondaryButtonClass} onClick={onClose}>
          Close
        </button>
        <button type="submit" className={primaryButtonClass} disabled={pending || text.trim() === ''}>
          {pending && <Loader2 className="h-3.5 w-3.5 animate-spin" aria-hidden="true" />}
          Add to tracker
        </button>
      </div>
    </form>
  );
}
