# Builds the Campfire database into a company of a given size.
#
# WHAT CHANGED AND WHY:
#
# The old model was Campfire's own performance seed — 10,000 users and one room
# containing all of them — with power-law rooms layered on top. A run then chose
# how many of those 10,000 to bring online, so "300 users" meant "300 of 10,000
# employees, 3% concurrency", and the all-hands room cost 10,000 rows per post
# no matter what number you typed. That is a fine question but it is not the one
# being asked here.
#
# Here the number IS the company: EMPLOYEES users exist, all of them are online
# during a run, and every room is drawn from them. Ask for 300 and you get a
# 300-person company whose all-hands room has 300 members.
#
# THE SHAPE:
#
#   - EMPLOYEES users, each with a session, sharing one password digest.
#   - One all-hands room containing every employee. Real companies have one, it
#     is the expensive case, and a run decides how often it is written to
#     (ALL_HANDS_SHARE in the scenario, ~1% — an announcement channel).
#   - Team rooms sampled from a Pareto distribution over the employees, so most
#     are two to ten people and a few are large. Real chat looks like that.
#   - Message history in a fraction of rooms, so reads have something to cost.
#
# COMPLETION IS RECORDED BY THE CALLER:
#
# This script clears the marker before it touches anything and does NOT write it
# back. bin/seed-company.sh does that, after it has minted a session for every
# employee — because a company nobody can log into is not a finished company,
# and the marker has to be the last thing that happens or it certifies work that
# has not been done. It certified exactly that for one release: the marker
# landed three seconds before the sessions did.
#
# Run via:
#   docker exec <perf-container> bin/rails runner /rails/tmp/seed_company.rb
#
# Tunables (environment):
#   EMPLOYEES          company size, and therefore the VU count a run may use
#   ROOMS_PER_EMPLOYEE team rooms to create per employee   (default 1.5)
#   POWER_LAW_ALPHA    Pareto shape, lower = heavier tail  (default 1.8)
#   POWER_LAW_XM       smallest team room                  (default 2)
#   MESSAGES_PER_ROOM  history seeded per chosen room      (default 60)
#   HISTORY_SHARE      fraction of rooms given history     (default 0.1)

require "json"
require "securerandom"

EMPLOYEES = Integer(ENV.fetch("EMPLOYEES"))
ROOMS_PER_EMPLOYEE = Float(ENV.fetch("ROOMS_PER_EMPLOYEE", 1.5))
POWER_LAW_ALPHA = Float(ENV.fetch("POWER_LAW_ALPHA", 1.8))
POWER_LAW_XM = Integer(ENV.fetch("POWER_LAW_XM", 2))
MESSAGES_PER_ROOM = Integer(ENV.fetch("MESSAGES_PER_ROOM", 60))
HISTORY_SHARE = Float(ENV.fetch("HISTORY_SHARE", 0.1))

MARKER_PATH = "/rails/storage/seeded-company.json".freeze
ALL_HANDS_NAME = "All hands".freeze

raise "EMPLOYEES must be at least 2" if EMPLOYEES < 2

# Deterministic, so the same company size always produces the same rooms and two
# runs at the same size are measuring the same place.
srand(1234)

# Phases are marked with ==>, the same contract bin/campfire-variant uses: the
# runner service reads those lines to say what a seed is doing right now.
def log(message) = warn("==> #{message}")

# ── nothing is a company until the end ────────────────────────────────────────
File.delete(MARKER_PATH) if File.exist?(MARKER_PATH)

started = Time.current
now = Time.current

# ── tear down whatever was here ───────────────────────────────────────────────
#
# A company is replaced wholesale rather than adjusted: the previous one had a
# different size, different rooms and different history, and leaving any of it
# behind would make the measurement a mixture of two companies.
log "clearing the previous company"
ActiveRecord::Base.connection.transaction do
  ActionText::RichText.where(record_type: "Message").delete_all
  Message.delete_all
  Membership.delete_all
  Room.delete_all
  Session.delete_all
end

# ── the employees ─────────────────────────────────────────────────────────────
#
# insert_all rather than User.create!: it skips has_secure_password's per-user
# bcrypt (one digest is computed and shared, which is the whole point of a
# throwaway performance database) and skips the after_create hook that joins a
# new user to every open room, which would build memberships this script is
# about to build correctly itself.
log "creating #{EMPLOYEES} employees"
digest = BCrypt::Password.create("performance", cost: BCrypt::Engine::MIN_COST).to_s

existing = User.count
User.delete_all if existing.positive?

User.insert_all(
  (1..EMPLOYEES).map do |n|
    {
      name: "Employee #{n}",
      email_address: "user#{n}@example.com",
      password_digest: digest,
      role: 0,
      status: 0,
      created_at: now,
      updated_at: now
    }
  end
)

employee_ids = User.order(:id).pluck(:id)

# One session per employee, which is what bin/mint-sessions.sh signs into a
# cookie. Tokens are generated here because insert_all skips has_secure_token.
log "creating #{EMPLOYEES} sessions"
Session.insert_all(
  employee_ids.map do |user_id|
    {
      user_id: user_id,
      token: SecureRandom.alphanumeric(24),
      last_active_at: now,
      created_at: now,
      updated_at: now
    }
  end
)

# ── the rooms ─────────────────────────────────────────────────────────────────
creator_id = employee_ids.first

def create_room(name, creator_id, now)
  Room.insert_all([ { name: name, type: "Rooms::Closed", creator_id: creator_id, created_at: now, updated_at: now } ])
  Room.order(:id).last.id
end

log "creating the all-hands room with every employee in it"
all_hands_id = create_room(ALL_HANDS_NAME, creator_id, now)
employee_ids.each_slice(5_000) do |slice|
  Membership.insert_all(
    slice.map { |user_id| { room_id: all_hands_id, user_id: user_id, involvement: "everything", connections: 0, created_at: now, updated_at: now } }
  )
end

# Pareto: most rooms are a handful of people, a few are large. Clamped to the
# company, because a room cannot have more members than the company has.
def pareto_sample(alpha, xm, xmax)
  size = (xm * ((1 - rand)**(-1.0 / alpha))).floor
  size.clamp(xm, xmax)
end

team_room_count = (EMPLOYEES * ROOMS_PER_EMPLOYEE).round
log "creating #{team_room_count} team rooms, Pareto over #{EMPLOYEES} employees"

team_rooms = []
sizes = []

team_room_count.times do |index|
  size = [ pareto_sample(POWER_LAW_ALPHA, POWER_LAW_XM, EMPLOYEES), EMPLOYEES ].min
  members = employee_ids.sample(size)
  room_id = create_room(format("team-%05d", index), members.first, now)

  Membership.insert_all(
    members.map { |user_id| { room_id: room_id, user_id: user_id, involvement: "everything", connections: 0, created_at: now, updated_at: now } }
  )

  team_rooms << room_id
  sizes << size
end

# ── history ───────────────────────────────────────────────────────────────────
#
# Not every room: a read has to cost something, but seeding history everywhere
# is the slowest part of a seed and buys nothing once reads are hitting pages.
with_history = team_rooms.each_slice([ (1 / HISTORY_SHARE).round, 1 ].max).map(&:first)
log "seeding #{MESSAGES_PER_ROOM} messages into #{with_history.length} rooms"

SENTENCES = [
  "Deploy went out, watching the error rate now.",
  "Anyone else seeing the timeout on staging?",
  "I pushed a fix for that, should be green shortly.",
  "Numbers from last week are in the doc.",
  "That's a known issue, there's a ticket open.",
  "Confirmed fixed on my end, thanks."
].freeze

with_history.each do |room_id|
  members = Membership.where(room_id: room_id).pluck(:user_id)
  next if members.empty?

  base = MESSAGES_PER_ROOM.minutes.ago
  rows = (0...MESSAGES_PER_ROOM).map do |i|
    {
      room_id: room_id,
      creator_id: members[i % members.length],
      client_message_id: SecureRandom.uuid,
      created_at: base + i.minutes,
      updated_at: base + i.minutes
    }
  end
  Message.insert_all(rows)

  # The body is Action Text, and a message with no body renders as empty rather
  # than as a message. Inserted directly for the same reason as everything else
  # here: one statement per room instead of one callback chain per message.
  message_ids = Message.where(room_id: room_id).order(:id).last(MESSAGES_PER_ROOM).pluck(:id)
  ActionText::RichText.insert_all(
    message_ids.each_with_index.map do |message_id, i|
      {
        name: "body",
        body: "<div>#{SENTENCES[i % SENTENCES.length]} (##{i})</div>",
        record_type: "Message",
        record_id: message_id,
        created_at: now,
        updated_at: now
      }
    end
  )
end

# ── the manifest ──────────────────────────────────────────────────────────────
#
# Printed, not written. The caller mints sessions next and writes this back as
# the marker once that has succeeded.
sorted = sizes.sort
manifest = {
  "employees" => EMPLOYEES,
  "all_hands_room_id" => all_hands_id,
  "team_rooms" => team_rooms,
  "rooms" => [ all_hands_id ] + team_rooms,
  "team_room_sizes" => {
    "median" => sorted[sorted.length / 2],
    "p95" => sorted[(sorted.length * 0.95).floor],
    "max" => sorted.last
  },
  "seeded_at" => Time.current.iso8601,
  "took_seconds" => (Time.current - started).round
}

log "rooms done in #{manifest['took_seconds']}s — #{EMPLOYEES} employees, #{team_rooms.length + 1} rooms " \
    "(team median #{manifest['team_room_sizes']['median']}, p95 #{manifest['team_room_sizes']['p95']})"

puts JSON.generate(manifest)
