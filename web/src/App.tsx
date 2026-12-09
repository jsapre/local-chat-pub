import { useCallback, useEffect, useState } from "react";
import { authClient, isUnauthenticated } from "./api.ts";
import { ChatScreen } from "./components/ChatScreen.tsx";
import { JoinScreen } from "./components/JoinScreen.tsx";
import type { User } from "./gen/tnchi/chat/v1/chat_pb.ts";

/** undefined = still checking the session cookie; null = not joined. */
type SessionState = User | null | undefined;

export function App() {
  const [user, setUser] = useState<SessionState>(undefined);
  const [error, setError] = useState<string | null>(null);
  // Why the user was signed out (shown on the join screen), if we know.
  const [notice, setNotice] = useState<string | null>(null);

  const onJoined = useCallback((u: User) => {
    setNotice(null);
    setUser(u);
  }, []);
  const onSignedOut = useCallback((reason?: string) => {
    setNotice(reason ?? null);
    setUser(null);
  }, []);

  useEffect(() => {
    const ctrl = new AbortController();
    authClient
      .me({}, { signal: ctrl.signal })
      .then((res) => setUser(res.user ?? null))
      .catch((err: unknown) => {
        if (ctrl.signal.aborted) return;
        if (isUnauthenticated(err)) setUser(null);
        else setError("Can't reach the chat server. Is it still running?");
      });
    return () => ctrl.abort();
  }, []);

  if (error) return <div className="center-screen muted">{error}</div>;
  if (user === undefined) return <div className="center-screen muted">Connecting…</div>;
  if (user === null) return <JoinScreen onJoined={onJoined} notice={notice} />;
  return <ChatScreen user={user} onSignedOut={onSignedOut} />;
}
