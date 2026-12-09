// Container healthcheck that needs only the Node.js runtime.
// The production image ships without a shell, busybox, wget or curl, so the
// healthcheck can no longer be `wget --spider ...`.
const http = require('node:http');

const req = http.get(
  { host: '127.0.0.1', port: Number(process.env.PORT) || 3000, path: '/', timeout: 2500 },
  (res) => {
    res.resume();
    process.exit(res.statusCode >= 200 && res.statusCode < 400 ? 0 : 1);
  },
);
req.on('timeout', () => {
  req.destroy();
  process.exit(1);
});
req.on('error', () => process.exit(1));
