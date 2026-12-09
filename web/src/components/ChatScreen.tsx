import { useCallback, useEffect, useState, type FormEvent } from "react";
import { authClient, errorMessage, isUnauthenticated, roomClient } from "../api.ts";
import type { Room, User } from "../gen/tnchi/chat/v1/chat_pb.ts";
import { AdminPanel } from "./AdminPanel.tsx";
import { RoomView } from "./RoomView.tsx";

const ROOM_KEY = "tnchi.room";

function rememberRoom(id: string) {
  try {
    localStorage.setItem(ROOM_KEY, id);
  } catch {
    /* ignore */
  }
}

function forgetRoom(id: string) {
  try {
    if (localStorage.getItem(ROOM_KEY) === id) localStorage.removeItem(ROOM_KEY);
  } catch {
    /* ignore */
  }
}

function lastRoom(): string | null {
  try {
    return localStorage.getItem(ROOM_KEY);
  } catch {
    return null;
  }
}

const SESSION_ENDED = "Your session has ended. Join again to continue.";

type Props = { user: User; onSignedOut: (reason?: string) => void };

export function ChatScreen({ user, onSignedOut }: Props) {
  const [rooms, setRooms] = useState<Room[]>([]);
  const [activeId, setActiveId] = useState<string | null>(null);
  // Admins can swap the room view for the user-management panel.
  const [adminOpen, setAdminOpen] = useState(false);
  // On narrow screens the room list and the room view are separate "pages".
  const [showList, setShowList] = useState(false);
  const [newRoom, setNewRoom] = useState("");
  const [error, setError] = useState<string | null>(null);
  // Informational, e.g. why we left a room.
  const [notice, setNotice] = useState<string | null>(null);

  const handleError = useCallback(
    (err: unknown) => {
      if (isUnauthenticated(err)) onSignedOut(SESSION_ENDED);
      else setError(errorMessage(err));
    },
    [onSignedOut],
  );

  useEffect(() => {
    roomClient
      .listRooms({})
      .then((res) => {
        setRooms(res.rooms);
        const saved = lastRoom();
        const initial = res.rooms.find((r) => r.id === saved) ?? res.rooms[0];
        setActiveId(initial?.id ?? null);
      })
      .catch(handleError);
  }, [handleError]);

  const addRoom = useCallback((room: Room) => {
    setRooms((prev) => (prev.some((r) => r.id === room.id) ? prev : [...prev, room]));
  }, []);

  const removeRoom = useCallback((id: string) => {
    setRooms((prev) => prev.filter((r) => r.id !== id));
    forgetRoom(id);
  }, []);

  // The open room was deleted: go back to the room list ("main screen").
  const leaveDeletedRoom = useCallback(
    (room: Room, byMe: boolean) => {
      removeRoom(room.id);
      setActiveId((cur) => (cur === room.id ? null : cur));
      setShowList(true);
      setNotice(byMe ? `You deleted #${room.name}.` : `#${room.name} was deleted by an admin.`);
    },
    [removeRoom],
  );

  function selectRoom(id: string) {
    setNotice(null);
    setActiveId(id);
    setAdminOpen(false);
    setShowList(false);
    rememberRoom(id);
  }

  async function createRoom(e: FormEvent) {
    e.preventDefault();
    const name = newRoom.trim();
    if (!name) return;
    setError(null);
    try {
      const res = await roomClient.createRoom({ name });
      if (res.room) {
        addRoom(res.room);
        selectRoom(res.room.id);
      }
      setNewRoom("");
    } catch (err) {
      handleError(err);
    }
  }

  const [signingOut, setSigningOut] = useState(false);

  async function signOut() {
    setSigningOut(true);
    try {
      await authClient.logout({});
    } catch (err) {
      // Already signed out (e.g. by an admin) is fine; anything else is shown.
      if (!isUnauthenticated(err)) {
        setError(errorMessage(err));
        setSigningOut(false);
        return;
      }
    }
    onSignedOut();
  }

  const active = rooms.find((r) => r.id === activeId);

  return (
    <div className={`layout ${showList ? "show-list" : ""}`}>
      <aside className="sidebar">
        <header className="sidebar-head">
          <div className="me">
            <strong>Rooms</strong>
            <span className="muted small">
              as {user.nickname}
              {user.isAdmin && " (admin)"}
            </span>
          </div>
          <button className="head-action" onClick={() => void signOut()} disabled={signingOut}>
            Sign out
          </button>
        </header>
        {user.isAdmin && (
          <button
            className={`room-item admin-link ${adminOpen ? "active" : ""}`}
            onClick={() => {
              setAdminOpen(true);
              setShowList(false);
            }}
          >
            Manage users
          </button>
        )}
        <nav className="room-list">
          {rooms.map((r) => (
            <button
              key={r.id}
              className={`room-item ${r.id === activeId && !adminOpen ? "active" : ""}`}
              onClick={() => selectRoom(r.id)}
            >
              # {r.name}
            </button>
          ))}
        </nav>
        <form className="new-room" onSubmit={createRoom}>
          <input
            value={newRoom}
            onChange={(e) => setNewRoom(e.target.value)}
            placeholder="New room"
            maxLength={64}
            aria-label="New room name"
          />
          <button type="submit" disabled={!newRoom.trim()}>
            Add
          </button>
        </form>
        {notice && (
          <p className="notice small sidebar-notice" role="status">
            {notice}
          </p>
        )}
        {error && <p className="error small pad">{error}</p>}
      </aside>

      <main className="main">
        {adminOpen ? (
          <AdminPanel onBack={() => setShowList(true)} onError={handleError} />
        ) : active ? (
          <RoomView
            key={active.id}
            room={active}
            me={user}
            onBack={() => setShowList(true)}
            onRoomCreated={addRoom}
            onRoomRemoved={removeRoom}
            onDeleted={leaveDeletedRoom}
            onError={handleError}
            onSignedOut={onSignedOut}
          />
        ) : (
          <div className="center-screen muted">Pick or create a room.</div>
        )}
      </main>
    </div>
  );
}
