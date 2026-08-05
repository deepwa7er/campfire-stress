# Seeds rooms at controlled membership sizes, so fan-out cost can be measured as
# a curve instead of at two unrepresentative points.
#
# The stock performance seed distributes memberships with `MOD(index, id) = 0`,
# which produces exactly one room of 10,000 members and 200 rooms of 18 or fewer
# (median: 4). Nothing in between exists, so "how does Campfire scale with room
# size?" is unanswerable — and 10,000 members is an outlier no real account has.
#
# Rooms here PARTITION the user pool: for size S and pool P, this creates
# ceil(P / S) rooms and splits users 1..P into consecutive groups of S. Every
# pool user therefore belongs to exactly one room of each size, so a virtual user
# can always find its room for the size under test, and load spreads across the
# rooms rather than piling into one.
#
# Two different fan-outs are being controlled here, and they are worth keeping
# apart when reading results:
#
#   membership fan-out — `unread_memberships` does one UPDATE across every
#                        membership row in the room. Scales with room SIZE.
#   subscriber fan-out — a turbo-stream frame per *connected* client. Scales
#                        with how many VUs happen to be in that room.
#
# Run via:
#   docker exec <perf-container> bin/rails runner /rails/tmp/seed_rooms.rb
#
# Prints a JSON manifest to stdout: {"10":[ids...],"50":[ids...],...}
#
# Tunables (environment):
#   SIZES              comma-separated room sizes   (default 10,50,100,500,1000)
#   POOL               users to partition           (default 800)
#   MESSAGES_PER_ROOM  history seeded per room      (default 60)

require "json"

SIZES = ENV.fetch("SIZES", "10,50,100,500,1000").split(",").map { |s| Integer(s.strip) }
POOL = Integer(ENV.fetch("POOL", 800))
MESSAGES_PER_ROOM = Integer(ENV.fetch("MESSAGES_PER_ROOM", 60))

NAME_PREFIX = "size-".freeze

SENTENCES = [
  "Deploy went out, watching the error rate now.",
  "Anyone else seeing the timeout on staging?",
  "I pushed a fix for that, should be green shortly.",
  "Numbers from last week are in the doc.",
  "That's a known issue, there's a ticket open.",
  "Confirmed fixed on my end, thanks."
].freeze

creator = User.order(:id).first
raise "no users seeded; is this the performance environment?" if creator.nil?

pool_ids = User.order(:id).limit(POOL).ids
raise "user pool is empty" if pool_ids.empty?

# Idempotent: drop any previously seeded sized rooms so re-running with different
# sizes does not leave stale rooms that later runs would still route traffic to.
stale = Room.where("name LIKE ?", "#{NAME_PREFIX}%")
if stale.exists?
  warn "removing #{stale.count} previously seeded sized rooms"
  stale.destroy_all
end

manifest = {}

SIZES.each do |size|
  # When the requested size exceeds the pool, one room is built from the first
  # `size` users overall. Members past the pool are never virtual users, which is
  # fine: they still cost a membership row on every write, which is the point.
  groups =
    if size >= pool_ids.length
      [ User.order(:id).limit(size).ids ]
    else
      pool_ids.each_slice(size).to_a
    end

  room_ids = []

  groups.each_with_index do |member_ids, index|
    room = Rooms::Closed.create!(
      name: format("%s%05d-%02d", NAME_PREFIX, size, index),
      creator: creator
    )

    rows = member_ids.map { |user_id| { room_id: room.id, user_id: user_id } }
    Membership.insert_all(rows) if rows.any?

    room_ids << room.id
  end

  # Message history, so reads in these rooms cost something. Seeded into the
  # first room of each size only: filling every room of size 10 (80 of them at
  # the default pool) would take far longer than it is worth, and read cost does
  # not vary with which room of a given size is hit.
  first = Room.find(room_ids.first)
  members = first.users.limit(20).to_a
  base = MESSAGES_PER_ROOM.minutes.ago

  MESSAGES_PER_ROOM.times do |i|
    first.messages.create!(
      body: "#{SENTENCES[i % SENTENCES.length]} (##{i})",
      creator: members[i % members.length],
      created_at: base + i.minutes
    )
  end

  manifest[size.to_s] = room_ids
  warn "size #{size}: #{room_ids.length} room(s), #{MESSAGES_PER_ROOM} messages in ##{room_ids.first}"
end

puts JSON.generate(manifest)
