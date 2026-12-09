import { useState, type FormEvent } from "react";
import { authClient, errorMessage } from "../api.ts";
import type { User } from "../gen/tnchi/chat/v1/chat_pb.ts";

const NICK_KEY = "tnchi.nickname";

function savedNickname(): string {
  try {
    return localStorage.getItem(NICK_KEY) ?? "";
  } catch {
    return "";
  }
}

export function JoinScreen({ onJoined, notice }: { onJoined: (u: User) => void; notice: string | null }) {
  const [pin, setPin] = useState("");
  const [nickname, setNickname] = useState(savedNickname);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function submit(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const res = await authClient.join({ pin: pin.trim(), nickname: nickname.trim() });
      try {
        localStorage.setItem(NICK_KEY, nickname.trim());
      } catch {
        /* storage unavailable (private mode) – fine */
      }
      if (res.user) onJoined(res.user);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="center-screen">
      <form className="card join" onSubmit={submit}>
        <h1>tnchi chat</h1>
        {notice && (
          <p className="notice" role="status">
            {notice}
          </p>
        )}
        <p className="muted">Enter the PIN shown on the server and pick a name.</p>
        <label>
          PIN
          <input
            value={pin}
            onChange={(e) => setPin(e.target.value)}
            inputMode="numeric"
            autoComplete="off"
            placeholder="1234-5678-9012"
            aria-describedby="pin-hint"
            required
            autoFocus
          />
          <span id="pin-hint" className="muted small">
            Dashes and spaces are optional.
          </span>
        </label>
        <label>
          Nickname
          <input
            value={nickname}
            onChange={(e) => setNickname(e.target.value)}
            maxLength={32}
            autoComplete="nickname"
            required
          />
        </label>
        {error && <p className="error">{error}</p>}
        <button type="submit" className="primary" disabled={busy}>
          {busy ? "Joining…" : "Join"}
        </button>
      </form>
    </div>
  );
}
