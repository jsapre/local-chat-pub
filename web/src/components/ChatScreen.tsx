import { useCallback, useEffect, useState, type FormEvent } from "react";
import { errorMessage, isUnauthenticated, roomClient } from "../api.ts";
import type { Room, User } from "../gen/tnchi/chat/v1/chat_pb.ts";
import { RoomView } from "./RoomView.tsx";

const ROOM_KEY = "tnchi.room";

function rememberRoom(id: string) {
  try {
    localStorage.setItem(ROOM_KEY, id);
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

export function ChatScreen({ user, onSignedOut }: { user: User; onSignedOut: () => void }) {
  const [rooms, setRooms] = useState<Room[]>([]);
  const [activeId, setActiveId] = useState<string | null>(null);
  // On narrow screens the room list and the room view are separate "pages".
  const [showList, setShowList] = useState(false);
  const [newRoom, setNewRoom] = useState("");
  const [error, setError] = useState<string | null>(null);

  const handleError = useCallback(
    (err: unknown) => {
      if (isUnauthenticated(err)) onSignedOut();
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

  function selectRoom(id: string) {
    setActiveId(id);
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

  const active = rooms.find((r) => r.id === activeId);

  return (
    <div className={`layout ${showList ? "show-list" : ""}`}>
      <aside className="sidebar">
        <header className="sidebar-head">
          <strong>Rooms</strong>
          <span className="muted small">as {user.nickname}</span>
        </header>
        <nav className="room-list">
          {rooms.map((r) => (
            <button
              key={r.id}
              className={`room-item ${r.id === activeId ? "active" : ""}`}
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
        {error && <p className="error small pad">{error}</p>}
      </aside>

      <main className="main">
        {active ? (
          <RoomView
            key={active.id}
            room={active}
            me={user}
            onBack={() => setShowList(true)}
            onRoomCreated={addRoom}
            onError={handleError}
          />
        ) : (
          <div className="center-screen muted">Pick or create a room.</div>
        )}
      </main>
    </div>
  );
}
