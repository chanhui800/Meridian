const http = require('node:http');

const port = Number(process.argv[2]);
if (!Number.isInteger(port) || port < 1 || port > 65535) {
  throw new Error('a valid backend port is required');
}

const server = http.createServer((request, response) => {
  if (request.url === '/api/events') {
    response.writeHead(200, {
      'Content-Type': 'text/event-stream',
      'Cache-Control': 'no-cache',
      'Connection': 'keep-alive',
    });
    response.write(': connected\n\n');
    const timer = setTimeout(() => response.write('data: ready\n\n'), 150);
    response.on('close', () => clearTimeout(timer));
    return;
  }
  response.writeHead(200, {
    'Content-Type': 'text/plain',
    'X-Backend-Protocol': `HTTP/${request.httpVersion}`,
  });
  response.end(`HTTP/${request.httpVersion}`);
});

server.on('upgrade', (_request, socket) => {
  socket.write('HTTP/1.1 101 Switching Protocols\r\n');
  socket.write('Upgrade: websocket\r\nConnection: Upgrade\r\n');
  socket.write('Sec-WebSocket-Accept: synthetic\r\n\r\n');
  socket.write('upstream-ready');
  socket.on('data', (payload) => socket.write(payload));
});

server.listen(port, '127.0.0.1');
