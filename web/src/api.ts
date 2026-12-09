import { Code, ConnectError, createClient } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { AdminService, AuthService, ChatService, RoomService } from "./gen/tnchi/chat/v1/chat_pb.ts";

// Same origin in production (served by the Go binary) and in dev (Vite proxy).
const transport = createConnectTransport({ baseUrl: window.location.origin });

export const authClient = createClient(AuthService, transport);
export const roomClient = createClient(RoomService, transport);
export const chatClient = createClient(ChatService, transport);
export const adminClient = createClient(AdminService, transport);

export function isUnauthenticated(err: unknown): boolean {
  return ConnectError.from(err).code === Code.Unauthenticated;
}

export function isNotFound(err: unknown): boolean {
  return ConnectError.from(err).code === Code.NotFound;
}

export function isAbort(err: unknown): boolean {
  return ConnectError.from(err).code === Code.Canceled;
}

export function errorMessage(err: unknown): string {
  return ConnectError.from(err).rawMessage;
}

export class UploadError extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

/**
 * Uploads a file to a room. The server stores it, creates a chat message and
 * streams that message to everyone in the room (including us).
 * Uses XMLHttpRequest because fetch has no upload progress.
 */
export function uploadFile(
  roomId: string,
  file: File,
  onProgress?: (fraction: number) => void,
): Promise<void> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("POST", `/files/upload/${encodeURIComponent(roomId)}`);
    xhr.upload.onprogress = (e) => {
      if (e.lengthComputable) onProgress?.(e.loaded / e.total);
    };
    xhr.onload = () => {
      if (xhr.status >= 200 && xhr.status < 300) resolve();
      else reject(new UploadError(xhr.status, xhr.responseText.trim() || `Upload failed (${xhr.status})`));
    };
    xhr.onerror = () => reject(new UploadError(0, "Network error during upload"));
    const form = new FormData();
    form.append("file", file, file.name);
    xhr.send(form);
  });
}

export function fileUrl(fileId: string): string {
  return `/files/${encodeURIComponent(fileId)}`;
}
