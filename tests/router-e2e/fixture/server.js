const http = require('http');
const crypto = require('crypto');

// Change this literal before building each app/revision fixture.
const workload = 'connection-probe';
const instance = crypto.randomUUID();
const connections = new WeakMap();
let nextConnection = 0;

function message(socket, id, sequence) {
    if (!connections.has(socket)) connections.set(socket, ++nextConnection);
    return {workload, instance, connection: connections.get(socket), id, sequence};
}

const server = http.createServer((req, res) => {
    const url = new URL(req.url, 'http://fixture');
    const id = url.searchParams.get('id');
    res.setHeader('content-type', 'application/json');
    if (url.pathname !== '/stream') {
        res.end(JSON.stringify(message(req.socket, id, 0)));
        return;
    }
    res.setHeader('content-type', 'application/x-ndjson');
    res.flushHeaders();
    let sequence = 0;
    const emit = () => res.write(JSON.stringify(message(req.socket, id, sequence++)) + '\n');
    emit();
    const timer = setInterval(emit, 50);
    res.on('close', () => clearInterval(timer));
});

server.on('upgrade', (req, socket) => {
    if (typeof req.headers['sec-websocket-key'] !== 'string' ||
        req.headers['sec-websocket-version'] !== '13') {
        socket.end('HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n');
        return;
    }
    const accept = crypto.createHash('sha1')
        .update(req.headers['sec-websocket-key'] + '258EAFA5-E914-47DA-95CA-C5AB0DC85B11')
        .digest('base64');
    socket.write('HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n' +
        'Connection: Upgrade\r\nSec-WebSocket-Accept: ' + accept + '\r\n\r\n');
    const id = new URL(req.url, 'http://fixture').searchParams.get('id');
    let sequence = 0;
    const emit = () => {
        const data = Buffer.from(JSON.stringify(message(socket, id, sequence++)));
        const header = Buffer.alloc(data.length < 126 ? 2 : 4);
        header[0] = 0x81;
        header[1] = data.length < 126 ? data.length : 126;
        if (data.length >= 126) header.writeUInt16BE(data.length, 2);
        socket.write(Buffer.concat([header, data]));
    };
    emit();
    const timer = setInterval(emit, 50);
    const stop = () => clearInterval(timer);
    socket.on('close', stop);
    socket.on('error', stop);
});

server.keepAliveTimeout = 120000;
server.listen(Number(process.env.PORT || 8080), process.env.LAMPYR_LISTEN_HOST || '0.0.0.0');
