export function watchGoRuntimeExit(runPromise, onExit) {
  if (typeof onExit !== "function") throw new TypeError("A Go runtime exit callback is required");
  let notified = false;
  const notify = (error) => {
    if (notified) return;
    notified = true;
    const normalized = error instanceof Error ? error : new Error(String(error || "Go WebAssembly runtime exited unexpectedly"));
    try { onExit(normalized); } catch {}
  };
  Promise.resolve(runPromise).then(
    () => notify(new Error("Go WebAssembly runtime exited unexpectedly")),
    (error) => notify(error)
  );
  return () => notified;
}
