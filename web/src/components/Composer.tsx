import { useRef, useState, type FormEvent, type KeyboardEvent } from "react";

type Props = {
  onSend: (text: string) => Promise<void>;
  onFiles: (files: File[]) => Promise<void>;
  onError: (err: unknown) => void;
};

export function Composer({ onSend, onFiles, onError }: Props) {
  const [text, setText] = useState("");
  const [sending, setSending] = useState(false);
  const fileInput = useRef<HTMLInputElement>(null);

  async function submit(e?: FormEvent) {
    e?.preventDefault();
    const t = text.trim();
    if (!t || sending) return;
    setSending(true);
    try {
      await onSend(t);
      setText("");
    } catch (err) {
      onError(err);
    } finally {
      setSending(false);
    }
  }

  function onKeyDown(e: KeyboardEvent<HTMLTextAreaElement>) {
    // Enter sends; Shift+Enter inserts a newline. Ignore while an IME is composing.
    if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void submit();
    }
  }

  function pickFiles(list: FileList | null) {
    if (list && list.length > 0) void onFiles([...list]);
    if (fileInput.current) fileInput.current.value = "";
  }

  return (
    <form className="composer" onSubmit={submit}>
      <button type="button" className="attach" onClick={() => fileInput.current?.click()} aria-label="Attach files">
        +
      </button>
      <input ref={fileInput} type="file" multiple hidden onChange={(e) => pickFiles(e.target.files)} />
      <textarea
        value={text}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={onKeyDown}
        onPaste={(e) => {
          if (e.clipboardData.files.length > 0) {
            e.preventDefault();
            pickFiles(e.clipboardData.files);
          }
        }}
        placeholder="Message"
        rows={1}
        maxLength={4000}
      />
      <button type="submit" className="primary" disabled={!text.trim() || sending}>
        Send
      </button>
    </form>
  );
}
