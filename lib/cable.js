// A minimal Action Cable client over k6's WebSocket API.
//
// Action Cable multiplexes many logical subscriptions over one socket. The wire
// protocol is small but strict:
//
//   server -> {"type":"welcome"}
//   client -> {"command":"subscribe","identifier":"<json string>"}
//   server -> {"type":"confirm_subscription","identifier":"<json string>"}
//   server -> {"type":"ping","message":<unix ts>}          (keepalive)
//   server -> {"identifier":"<json string>","message":<payload>}
//
// The `identifier` is a JSON *string* used verbatim as a routing key, so it must
// be byte-identical between the subscribe command and later broadcasts. We keep
// the exact serialization we sent and match on it.

import { WebSocket } from 'k6/experimental/websockets';

export class Cable {
  constructor(url, sessionCookie, metrics) {
    this.url = url;
    this.sessionCookie = sessionCookie;
    this.metrics = metrics;
    this.ws = null;
    this.welcomed = false;
    // identifier string -> { confirmed, sentAt, onMessage }
    this.subscriptions = new Map();
    this.pending = [];
    this.closed = false;
  }

  connect(onWelcome) {
    const startedAt = Date.now();

    this.ws = new WebSocket(this.url, null, {
      headers: { Cookie: `session_token=${this.sessionCookie}` },
    });

    this.ws.onopen = () => {
      this.metrics.cableConnect.add(Date.now() - startedAt);
    };

    this.ws.onmessage = (event) => this._dispatch(event.data, onWelcome);

    this.ws.onerror = (event) => {
      // A rejected/failed socket must not silently look like a healthy idle
      // client, or the fan-out numbers become a lie.
      this.metrics.errors.add(1, { stage: 'cable' });
    };

    this.ws.onclose = () => {
      this.closed = true;
    };
  }

  _dispatch(raw, onWelcome) {
    let frame;
    try {
      frame = JSON.parse(String(raw));
    } catch (e) {
      this.metrics.errors.add(1, { stage: 'cable_parse' });
      return;
    }

    if (frame.type === 'welcome') {
      this.welcomed = true;
      // Anything queued before the welcome arrived is legal to send now.
      for (const identifier of this.pending) this._sendSubscribe(identifier);
      this.pending = [];
      if (onWelcome) onWelcome();
      return;
    }

    if (frame.type === 'ping' || frame.type === 'confirm_subscription') {
      if (frame.type === 'confirm_subscription') {
        const sub = this.subscriptions.get(frame.identifier);
        if (sub && !sub.confirmed) {
          sub.confirmed = true;
          this.metrics.cableSubscribe.add(Date.now() - sub.sentAt);
        }
      }
      return;
    }

    if (frame.type === 'reject_subscription') {
      this.metrics.errors.add(1, { stage: 'cable_rejected' });
      return;
    }

    // A real broadcast.
    if (frame.identifier && frame.message !== undefined) {
      const sub = this.subscriptions.get(frame.identifier);
      if (sub && sub.onMessage) sub.onMessage(frame.message);
    }
  }

  subscribe(identifierObject, onMessage) {
    const identifier = JSON.stringify(identifierObject);
    this.subscriptions.set(identifier, {
      confirmed: false,
      sentAt: Date.now(),
      onMessage,
    });

    if (this.welcomed) {
      this._sendSubscribe(identifier);
    } else {
      this.pending.push(identifier);
    }
    return identifier;
  }

  unsubscribe(identifier) {
    if (!this.subscriptions.has(identifier)) return;
    this.subscriptions.delete(identifier);
    this._send({ command: 'unsubscribe', identifier });
  }

  _sendSubscribe(identifier) {
    const sub = this.subscriptions.get(identifier);
    if (sub) sub.sentAt = Date.now();
    this._send({ command: 'subscribe', identifier });
  }

  _send(payload) {
    if (this.closed || !this.ws) return;
    try {
      this.ws.send(JSON.stringify(payload));
    } catch (e) {
      this.metrics.errors.add(1, { stage: 'cable_send' });
    }
  }

  close() {
    if (this.closed || !this.ws) return;
    this.closed = true;
    try {
      this.ws.close();
    } catch (e) {
      // Socket already torn down by the server; nothing useful to record.
    }
  }
}

// Identifier builders. These mirror what the Campfire front end sends; the
// channel classes on the server read exactly these params.
export const identifiers = {
  // RoomMessagesChannel refuses a raw room id on purpose. The signed stream name
  // is minted server-side and embedded in the room page, so it has to be scraped
  // from the HTML exactly as the browser does.
  roomMessages: (signedStreamName) => ({
    channel: 'RoomMessagesChannel',
    signed_stream_name: signedStreamName,
  }),
  presence: (roomId) => ({ channel: 'PresenceChannel', room_id: roomId }),
  unreadRooms: () => ({ channel: 'UnreadRoomsChannel' }),
  typing: (roomId) => ({ channel: 'TypingNotificationsChannel', room_id: roomId }),
};
