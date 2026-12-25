// Execution-context probe: evaluated by the driver in every default context to
// tell the applet frame from the top frame without Page.getFrameTree (the
// reference bridge disables that command: its frame filter can crash).
(() => {
  let name = '';
  let isTop = false;
  let url = '';
  try { name = String(window.name || ''); } catch (e) {}
  try { isTop = window.top === window; } catch (e) { isTop = false; }
  try { url = String(location.href || ''); } catch (e) {}
  return {
    name: name,
    is_top: isTop,
    url: url,
    has_wx: typeof wx !== 'undefined',
    has_cfg: typeof __wxConfig !== 'undefined',
    has_pages: typeof getCurrentPages === 'function'
  };
})()
