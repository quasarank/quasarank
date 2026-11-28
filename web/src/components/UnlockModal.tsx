import * as Dialog from '@radix-ui/react-dialog';
import { AlertCircle, KeyRound } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { UnauthorizedError, exchangeToken } from '../lib/api';

export interface UnlockModalProps {
  open: boolean;
  onUnlocked: () => void;
}

export function UnlockModal({ open, onUnlocked }: UnlockModalProps) {
  const [token, setToken] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = token.trim();
    if (!trimmed) {
      setErrorMessage('Enter the bootstrap token printed in your terminal.');
      return;
    }

    setSubmitting(true);
    setErrorMessage(null);
    try {
      await exchangeToken(trimmed);
      setToken('');
      onUnlocked();
    } catch (error) {
      if (error instanceof UnauthorizedError) {
        setErrorMessage('Invalid bootstrap token. Check your terminal output and try again.');
      } else if (error instanceof Error) {
        setErrorMessage(error.message);
      } else {
        setErrorMessage('Unable to unlock local session.');
      }
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog.Root open={open}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 bg-slate-900/50 backdrop-blur-xs" />
        <Dialog.Content
          onEscapeKeyDown={(event) => event.preventDefault()}
          onPointerDownOutside={(event) => event.preventDefault()}
          className="fixed top-1/2 left-1/2 w-full max-w-md -translate-x-1/2 -translate-y-1/2 rounded-xl border border-slate-200 bg-white p-6 shadow-xl focus:outline-none"
        >
          <div className="flex items-center gap-3">
            <div className="flex h-10 w-10 items-center justify-center rounded-lg bg-slate-100 text-slate-700">
              <KeyRound className="h-5 w-5" aria-hidden="true" />
            </div>
            <div>
              <Dialog.Title className="text-base font-semibold text-slate-900">
                Unlock Local Session
              </Dialog.Title>
              <Dialog.Description className="text-sm text-slate-600">
                Paste the bootstrap token printed when starting the local server.
              </Dialog.Description>
            </div>
          </div>

          <form onSubmit={handleSubmit} className="mt-5 space-y-4">
            <div>
              <label
                htmlFor="bootstrap-token-input"
                className="block text-sm font-medium text-slate-700"
              >
                Bootstrap Token
              </label>
              <input
                id="bootstrap-token-input"
                type="password"
                autoComplete="off"
                value={token}
                onChange={(event) => setToken(event.target.value)}
                disabled={submitting}
                placeholder="Paste bootstrap_token"
                className="mt-1.5 block w-full rounded-lg border border-slate-300 px-3 py-2 text-sm text-slate-900 shadow-xs focus:border-slate-900 focus:outline-none disabled:bg-slate-100"
              />
            </div>

            {errorMessage && (
              <div
                role="alert"
                className="flex items-start gap-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-700"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <span>{errorMessage}</span>
              </div>
            )}

            <div className="flex justify-end">
              <button
                type="submit"
                disabled={submitting}
                className="inline-flex items-center justify-center rounded-lg bg-slate-900 px-4 py-2 text-sm font-medium text-white hover:bg-slate-800 disabled:opacity-50"
              >
                {submitting ? 'Unlocking...' : 'Unlock'}
              </button>
            </div>
          </form>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
