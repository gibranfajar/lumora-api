-- Push notification aplikasi mobile (Expo): perangkat, riwayat, dan antrean kirim.
CREATE TABLE push_tokens (
  token text PRIMARY KEY, -- ExponentPushToken[...]
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE CASCADE,
  platform text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_push_tokens_customer_id ON push_tokens (customer_id);

CREATE TABLE notifications (
  id uuid PRIMARY KEY,
  customer_id uuid NOT NULL REFERENCES customers(id) ON DELETE CASCADE,
  title text NOT NULL,
  body text NOT NULL,
  data jsonb NOT NULL,
  read_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_notifications_customer_id ON notifications (customer_id, created_at DESC);

-- Satu baris per notifikasi per perangkat; dihapus setelah receipt Expo diterima.
CREATE TABLE push_queue (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  notification_id uuid NOT NULL REFERENCES notifications(id) ON DELETE CASCADE,
  token text NOT NULL,
  ticket_id text, -- terisi setelah diterima Expo
  attempts integer NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL,
  sent_at timestamptz,
  created_at timestamptz NOT NULL
);
CREATE INDEX idx_push_queue_pending ON push_queue (next_attempt_at) WHERE ticket_id IS NULL;
