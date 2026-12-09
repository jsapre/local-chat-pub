/**
 * Fits the chat layout to the part of the screen that is actually visible.
 *
 * On iOS the on-screen keyboard shrinks the visual viewport but not `100dvh`,
 * and Safari scrolls the page instead, which pushed the message box under the
 * keyboard. While tracking, this mirrors the visual viewport into
 * `--app-height` / `--app-top` and sets the `vv` class on <html>; styles.css
 * then sizes `.layout` from them. Android Chrome gets the same effect from the
 * `interactive-widget=resizes-content` viewport setting in index.html.
 */
export function trackVisualViewport(): void {
  const vv = window.visualViewport;
  if (!vv) return; // styles.css falls back to 100dvh / 100vh
  const root = document.documentElement;
  let frame = 0;

  const update = () => {
    frame = 0;
    // While pinch-zoomed the visual viewport is a magnified part of the page;
    // following it would shrink the app instead of zooming. Use 100dvh then.
    if (Math.abs(vv.scale - 1) > 0.01) {
      root.classList.remove("vv");
      return;
    }
    root.style.setProperty("--app-height", `${vv.height}px`);
    root.style.setProperty("--app-top", `${vv.offsetTop}px`);
    root.classList.add("vv");
  };
  const schedule = () => {
    if (!frame) frame = requestAnimationFrame(update);
  };

  vv.addEventListener("resize", schedule);
  vv.addEventListener("scroll", schedule);
  update();
}
