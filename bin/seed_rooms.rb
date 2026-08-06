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
# Prints a JSON manifest to stdout: {"10":[ids...],"50":[ids...],...} in bucket
# mode, or {"powerlaw":[ids...]} plus stats on stderr in power-law mode.
#
# Tunables (environment):
#   SIZES              comma-separated room sizes   (default 10,50,100,500,1000)
#   POOL               users to partition           (default 800)
#   MESSAGES_PER_ROOM  history seeded per room      (default 60)
#   POWER_LAW          when "1"/"true", sample sizes from Pareto instead of
#                      fixed SIZES. Produces a realistic heavy tail.
#   POWER_LAW_ALPHA    Pareto shape (default 1.8). Lower = heavier tail.
#   POWER_LAW_XM       Pareto minimum (default 2). Smallest room size.
#   POWER_LAW_MAX      clamp sampled size (default 1000).
#   ROOM_COUNT         how many rooms to generate in power-law mode (default 300)

require "json"

MESSAGES_PER_ROOM = Integer(ENV.fetch("MESSAGES_PER_ROOM", 60))
POOL = Integer(ENV.fetch("POOL", 800))

POWER_LAW = %w[1 true yes].include?(ENV.fetch("POWER_LAW", "0").downcase)
POWER_LAW_ALPHA = Float(ENV.fetch("POWER_LAW_ALPHA", 1.8))
POWER_LAW_XM = Integer(ENV.fetch("POWER_LAW_XM", 2))
POWER_LAW_MAX = Integer(ENV.fetch("POWER_LAW_MAX", 1000))
ROOM_COUNT = Integer(ENV.fetch("ROOM_COUNT", 300))

SIZES = ENV.fetch("SIZES", "10,50,100,500,1000").split(",").map { |s| Integer(s.strip) } unless POWER_LAW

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

if POWER_LAW
  # Power-law mode: each room's size is Pareto-sampled, members are random
  # (overlapping) rather than partitioned. This matches real chat: most rooms
  # are 2-10 people, a few are large, users belong to many rooms.
  srand(42) # deterministic so rooms.json is reproducible

  def pareto_sample(alpha, xm, xmax)
    u = rand
    # Inverse CDF of Pareto: xm * (1-U)^(-1/alpha)
    size = (xm * ((1 - u) ** (-1.0 / alpha))).floor
    [[size, xm].max, xmax].min
  end

  room_ids = []
  sampled_sizes = []

  ROOM_COUNT.times do |index|
    size = pareto_sample(POWER_LAW_ALPHA, POWER_LAW_XM, POWER_LAW_MAX)
    # cap size to pool length for sampling without replacement; larger sizes
    # clamp to pool (still realistic — a room can't exceed the user base)
    size = [size, pool_ids.length].min
    member_ids = pool_ids.sample(size)

    room = Rooms::Closed.create!(
      name: format("%s%05d-%02d", NAME_PREFIX, size, index),
      creator: creator
    )

    rows = member_ids.map { |user_id| { room_id: room.id, user_id: user_id } }
    Membership.insert_all(rows) if rows.any?

    room_ids << room.id
    sampled_sizes << size

    # Seed message history in ~10% of rooms (stratified by size) so reads have
    # cost without seeding every room (300 rooms × 60 messages = 18k, too slow)
    if index % 10 == 0
      members = room.users.limit(20).to_a
      base = MESSAGES_PER_ROOM.minutes.ago
      MESSAGES_PER_ROOM.times do |i|
        room.messages.create!(
          body: "#{SENTENCES[i % SENTENCES.length]} (##{i})",
          creator: members[i % members.length],
          created_at: base + i.minutes
        )
      end
    end
  end

  # Stats for stderr so the manifest on stdout stays clean
  sorted = sampled_sizes.sort
  median = sorted[sorted.length / 2]
  p95 = sorted[(sorted.length * 0.95).floor]
  p99 = sorted[(sorted.length * 0.99).floor]
  histogram = sampled_sizes.group_by { |s| s <= 10 ? "2-10" : s <= 30 ? "11-30" : s <= 100 ? "31-100" : s <= 300 ? "101-300" : "301-1000" }.transform_values(&:count)
  warn "power-law: #{ROOM_COUNT} rooms, alpha=#{POWER_LAW_ALPHA} xm=#{POWER_LAW_XM} max=#{POWER_LAW_MAX}"
  warn "  median=#{median} p95=#{p95} p99=#{p99} min=#{sorted.first} max=#{sorted.last}"
  warn "  histogram: #{histogram.inspect}"
  warn "  seeded #{(ROOM_COUNT / 10.0).ceil} rooms with #{MESSAGES_PER_ROOM} messages each"

  manifest["powerlaw"] = room_ids
  # Keep bucket keys empty for compatibility so chooseRoom with ROOM_SIZE still
  # fails cleanly rather than silently hitting hot room
  manifest["__powerlaw_sizes"] = sampled_sizes

  puts JSON.generate(manifest)
else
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
end
