import { useCallback, useState } from "react";

export function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

export function useMutationError(initial: string | null = null): [
  string | null,
  (e: unknown) => void,
  () => void,
  (msg: string | null) => void,
] {
  const [error, setError] = useState<string | null>(initial);
  const onError = useCallback((e: unknown) => setError(errorMessage(e)), []);
  const clear = useCallback(() => setError(null), []);
  return [error, onError, clear, setError];
}
