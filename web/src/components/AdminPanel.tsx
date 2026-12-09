import { useCallback, useEffect, useState } from "react";
import { adminClient, errorMessage, isAbort, isUnauthenticated } from "../api.ts";
import type { User, UserStatus } from "../gen/tnchi/chat/v1/chat_pb.ts";

const REFRESH_MS = 5000;

type Action = "logout" | "disable" | "enable";

type Props = {
  onBack: () => void;
  onError: (err: unknown) => void;
};

/** Lets an admin see who is online and sign users out or disable/enable them. */
export function AdminPanel({ onBack, onError }: Props) {
  const [users, setUsers] = useState<UserStatus[] | null>(null);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const fail = useCallback(
    (err: unknown) => {
      if (isAbort(err)) return;
      if (isUnauthenticated(err)) onError(err);
      else setNotice(errorMessage(err));
    },
    [onError],
  );

  // Bumping tick reloads the list now; it also reloads every REFRESH_MS.
  const [tick, setTick] = useState(0);
  const refresh = useCallback(() => setTick((t) => t + 1), []);

  useEffect(() => {
    const ctrl = new AbortController();
    adminClient
      .listUsers({}, { signal: ctrl.signal })
      .then((res) => setUsers(res.users))
      .catch(fail);
    const timer = setTimeout(() => setTick((t) => t + 1), REFRESH_MS);
    return () => {
      clearTimeout(timer);
      ctrl.abort();
    };
  }, [tick, fail]);

  async function act(user: User, action: Action) {
    const question =
      action === "logout"
        ? `Sign ${user.nickname} out? They can join again.`
        : action === "disable"
          ? `Disable ${user.nickname}? They are signed out and can't join until you enable them.`
          : null;
    if (question && !window.confirm(question)) return;
    setBusyId(user.id);
    setNotice(null);
    try {
      if (action === "logout") await adminClient.logoutUser({ userId: user.id });
      else await adminClient.setUserDisabled({ userId: user.id, disabled: action === "disable" });
      refresh();
    } catch (err) {
      fail(err);
    } finally {
      setBusyId(null);
    }
  }

  return (
    <section className="room">
      <header className="room-head">
        <button className="back" onClick={onBack} aria-label="Rooms">
          ‹
        </button>
        <div className="room-title">
          <strong>Manage users</strong>
          <span className="muted small">Online now, and disabled users</span>
        </div>
        <button className="head-action" onClick={refresh}>
          Refresh
        </button>
      </header>

      {notice && (
        <p className="error small pad" role="alert">
          {notice}
        </p>
      )}

      <div className="admin-list">
        {users === null && <p className="muted center">Loading…</p>}
        {users?.length === 0 && <p className="muted center">No one is online.</p>}
        {users?.map((s) => {
          const u = s.user;
          if (!u) return null;
          const busy = busyId === u.id;
          return (
            <div key={u.id} className="admin-user">
              <div className="admin-user-info">
                <strong>{u.nickname}</strong>
                <span className="badges">
                  {u.isAdmin && <span className="badge">admin</span>}
                  {s.online && <span className="badge on">online</span>}
                  {s.disabled && <span className="badge off">disabled</span>}
                </span>
              </div>
              {!u.isAdmin && (
                <div className="admin-actions">
                  {s.online && !s.disabled && (
                    <button disabled={busy} onClick={() => void act(u, "logout")}>
                      Log out
                    </button>
                  )}
                  {s.disabled ? (
                    <button className="primary" disabled={busy} onClick={() => void act(u, "enable")}>
                      Enable
                    </button>
                  ) : (
                    <button className="danger" disabled={busy} onClick={() => void act(u, "disable")}>
                      Disable
                    </button>
                  )}
                </div>
              )}
            </div>
          );
        })}
      </div>
    </section>
  );
}
