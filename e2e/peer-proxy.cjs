// Stands in front of a seeded peer so it reports another hostname: both servers
// run on this machine, and the aggregator skips a peer reporting its own (#279).
// Forwards everything to the peer and rewrites only /api/roster's "host".
// usage: node peer-proxy.cjs PORT PEER_PORT
const http = require('http');

const [port, peerPort] = process.argv.slice(2).map(Number);

http
  .createServer((req, res) => {
    const up = http.request(
      { host: '127.0.0.1', port: peerPort, path: req.url, method: req.method, headers: req.headers },
      (r) => {
        if (req.url !== '/api/roster') {
          res.writeHead(r.statusCode, r.headers);
          return r.pipe(res);
        }
        const chunks = [];
        r.on('data', (c) => chunks.push(c));
        r.on('end', () => {
          const body = JSON.stringify({ ...JSON.parse(Buffer.concat(chunks)), host: 'e2e-peer' });
          res.writeHead(r.statusCode, { 'content-type': r.headers['content-type'] });
          res.end(body);
        });
      },
    );
    up.on('error', () => res.writeHead(502).end());
    req.pipe(up);
  })
  .listen(port, '127.0.0.1');
