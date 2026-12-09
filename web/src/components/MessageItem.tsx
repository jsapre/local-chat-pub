import { fileUrl } from "../api.ts";
import { formatBytes, formatTime } from "../format.ts";
import type { Message } from "../gen/tnchi/chat/v1/chat_pb.ts";

type Props = { message: Message; mine: boolean; grouped: boolean };

export function MessageItem({ message: m, mine, grouped }: Props) {
  const file = m.file;
  return (
    <div className={`msg ${mine ? "mine" : ""} ${grouped ? "grouped" : ""}`}>
      {!grouped && (
        <div className="msg-meta">
          <strong>{mine ? "You" : m.author?.nickname}</strong>
          {m.author?.isAdmin && <span className="badge">admin</span>}
          <span className="muted small">{formatTime(m.createdAtMs)}</span>
        </div>
      )}
      <div className="bubble">
        {/* Rendered as text: React escapes it. Never use dangerouslySetInnerHTML here. */}
        {m.text && <p className="text">{m.text}</p>}
        {file && (
          <a className="file" href={fileUrl(file.id)} download={file.name}>
            {file.mimeType.startsWith("image/") && (
              <img src={fileUrl(file.id)} alt={file.name} loading="lazy" />
            )}
            <span className="file-name">📎 {file.name}</span>
            <span className="muted small">{formatBytes(file.size)}</span>
          </a>
        )}
      </div>
    </div>
  );
}
