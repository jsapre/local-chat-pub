import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { adminClient, chatClient, errorMessage, isAbort, isNotFound, isUnauthenticated, uploadFile } from "../api.ts";
import type { Message, Room, User } from "../gen/tnchi/chat/v1/chat_pb.ts";
import { Composer } from "./Composer.tsx";
import { MessageItem } from "./MessageItem.tsx";

const PAGE = 50;

/** Merge messages by id and keep them oldest-first. */
function merge(a: Message[], b: Message[]): Message[] {
  const byId = new Map<string, Message>();
  for (const m of a) byId.set(m.id, m);
  for (const m of b) byId.set(m.id, m);
  return [...byId.values()].sort((x, y) => Number(x.createdAtMs - y.createdAtMs));
}

type Props = {
  room: Room;
  me: User;
  onBack: () => void;
  onRoomCreated: (r: Room) => void;
  /** Another room was deleted: drop it from the list. */
  onRoomRemoved: (roomId: string) => void;
  /** This room was deleted (by `byMe`, or by some admin): leave it. */
  onDeleted: (room: Room, byMe: boolean) => void;
  onError: (err: unknown) => void;
  onSignedOut: (reason: string) => void;
};

export function RoomView({ room, me, onBack, onRoomCreated, onRoomRemoved, onDeleted, onError, onSignedOut }: Props) {
  const [messages, setMessages] = useState<Message[]>([]);
  const [online, setOnline] = useState<User[]>([]);
  const [connected, setConnected] = useState(false);
  const [hasMore, setHasMore] = useState(true);
  const [uploads, setUploads] = useState<{ name: string; progress: number }[]>([]);
  const [notice, setNotice] = useState<string | null>(null);
  const [deleting, setDeleting] = useState(false);

  const scroller = useRef<HTMLDivElement>(null);
  const stickToBottom = useRef(true);

  // Live subscription with reconnect. History is (re)loaded on each connect so
  // gaps while disconnected are filled; merge() dedupes.
  useEffect(() => {
    const ctrl = new AbortController();
    let delay = 1000;

    async function run() {
      while (!ctrl.signal.aborted) {
        try {
          const stream = chatClient.subscribe({ roomId: room.id }, { signal: ctrl.signal });
          chatClient
            .listMessages({ roomId: room.id, limit: PAGE }, { signal: ctrl.signal })
            .then((res) => {
              setMessages((prev) => merge(prev, res.messages));
              if (res.messages.length < PAGE) setHasMore(false);
            })
            .catch((err: unknown) => {
              // A deleted room also fails the stream, which handles it.
              if (!isAbort(err) && !isNotFound(err)) onError(err);
            });

          for await (const res of stream) {
            setConnected(true);
            delay = 1000;
            const ev = res.event;
            if (ev.case === "message") setMessages((prev) => merge(prev, [ev.value]));
            else if (ev.case === "presence") setOnline(ev.value.users);
            else if (ev.case === "roomCreated") onRoomCreated(ev.value);
            else if (ev.case === "roomDeleted") {
              if (ev.value.roomId !== room.id) onRoomRemoved(ev.value.roomId);
              else {
                // An admin deleted this room; the server closes the stream.
                onDeleted(room, false);
                return;
              }
            } else if (ev.case === "signedOut") {
              // An admin ended our session; the server closes the stream.
              onSignedOut(ev.value.reason);
              return;
            }
          }
        } catch (err) {
          if (ctrl.signal.aborted || isAbort(err)) return;
          if (isUnauthenticated(err)) return onError(err);
          // Deleted while we were disconnected (or before we opened it).
          if (isNotFound(err)) return onDeleted(room, false);
        }
        setConnected(false);
        await new Promise((r) => setTimeout(r, delay));
        delay = Math.min(delay * 2, 10_000);
      }
    }
    void run();
    return () => ctrl.abort();
  }, [room, onRoomCreated, onRoomRemoved, onDeleted, onError, onSignedOut]);

  // Keep the view pinned to the newest message unless the user scrolled up.
  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && stickToBottom.current) el.scrollTop = el.scrollHeight;
  }, [messages]);

  function onScroll() {
    const el = scroller.current;
    if (el) stickToBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80;
  }

  async function loadOlder() {
    const oldest = messages[0];
    if (!oldest) return;
    try {
      const res = await chatClient.listMessages({ roomId: room.id, beforeMs: oldest.createdAtMs, limit: PAGE });
      stickToBottom.current = false;
      setMessages((prev) => merge(res.messages, prev));
      if (res.messages.length < PAGE) setHasMore(false);
    } catch (err) {
      onError(err);
    }
  }

  const send = useCallback(
    async (text: string) => {
      stickToBottom.current = true;
      const res = await chatClient.sendMessage({ roomId: room.id, text });
      if (res.message) {
        const m = res.message;
        setMessages((prev) => merge(prev, [m]));
      }
    },
    [room.id],
  );

  async function deleteRoom() {
    if (!window.confirm(`Delete #${room.name} with all its messages and files? Everyone in it is moved out. This can't be undone.`)) return;
    setDeleting(true);
    setNotice(null);
    try {
      await adminClient.deleteRoom({ roomId: room.id });
      onDeleted(room, true);
    } catch (err) {
      if (isNotFound(err)) return onDeleted(room, false);
      if (isUnauthenticated(err)) return onError(err);
      setNotice(errorMessage(err));
      setDeleting(false);
    }
  }

  const sendFiles = useCallback(
    async (files: File[]) => {
      setNotice(null);
      stickToBottom.current = true;
      await Promise.all(
        files.map(async (file) => {
          const entry = { name: file.name, progress: 0 };
          setUploads((u) => [...u, entry]);
          try {
            await uploadFile(room.id, file, (p) => {
              entry.progress = p;
              setUploads((u) => [...u]);
            });
          } catch (err) {
            setNotice(`${file.name}: ${err instanceof Error ? err.message : String(err)}`);
          } finally {
            setUploads((u) => u.filter((x) => x !== entry));
          }
        }),
      );
    },
    [room.id],
  );

  return (
    <section className="room">
      <header className="room-head">
        <button className="back" onClick={onBack} aria-label="Rooms">
          ‹
        </button>
        <div className="room-title">
          <strong># {room.name}</strong>
          <span className="muted small">
            <span className={`dot ${connected ? "on" : ""}`} />
            {connected
              ? `${online.length} online${online.length ? ": " + online.map((u) => u.nickname).join(", ") : ""}`
              : "reconnecting…"}
          </span>
        </div>
        {me.isAdmin && (
          <button className="head-action danger" onClick={() => void deleteRoom()} disabled={deleting}>
            Delete
          </button>
        )}
      </header>

      <div className="messages" ref={scroller} onScroll={onScroll}>
        {hasMore && messages.length > 0 && (
          <button className="load-older" onClick={loadOlder}>
            Load older messages
          </button>
        )}
        {messages.length === 0 && <p className="muted center">No messages yet. Say hi!</p>}
        {messages.map((m, i) => (
          <MessageItem key={m.id} message={m} mine={m.author?.id === me.id} grouped={isGrouped(messages[i - 1], m)} />
        ))}
      </div>

      {uploads.map((u, i) => (
        <div key={i} className="upload-progress">
          Uploading {u.name}… {Math.round(u.progress * 100)}%
          <progress value={u.progress} max={1} />
        </div>
      ))}
      {notice && (
        <p className="error small pad" role="alert">
          {notice}
        </p>
      )}

      <Composer onSend={send} onFiles={sendFiles} onError={(e) => setNotice(errorMessage(e))} />
    </section>
  );
}

/** Consecutive messages from the same author within 5 minutes share a header. */
function isGrouped(prev: Message | undefined, m: Message): boolean {
  return !!prev && prev.author?.id === m.author?.id && Number(m.createdAtMs - prev.createdAtMs) < 5 * 60_000;
}
