# Seeds message history into the Campfire *performance* instance.
#
# The stock performance environment seeds users, rooms and memberships but zero
# messages, so `GET /rooms/:id/messages` returns 204 and read load is
# unrealistically cheap. This fills in a backlog so pagination, rendering and the
# full-text index all carry realistic weight.
#
# Messages are created through the model rather than insert_all on purpose:
# `has_rich_text :body` stores the body in action_text_rich_texts, and the
# Searchable concern maintains an FTS index in an after_create_commit hook.
# Bulk-inserting rows would produce messages that render blank and are invisible
# to search -- fast, but measuring the wrong application.
#
# Run via:
#   docker exec <perf-container> bin/rails runner /rails/tmp/seed_messages.rb
#
# Tunables (environment):
#   HOT_ROOM_ID    room that receives the deep backlog        (default 1)
#   HOT_COUNT      messages in the hot room                   (default 600)
#   OTHER_ROOMS    how many additional rooms to fill          (default 40)
#   OTHER_COUNT    messages per additional room               (default 150)

require "benchmark"

HOT_ROOM_ID = Integer(ENV.fetch("HOT_ROOM_ID", 1))
HOT_COUNT   = Integer(ENV.fetch("HOT_COUNT", 600))
OTHER_ROOMS = Integer(ENV.fetch("OTHER_ROOMS", 40))
OTHER_COUNT = Integer(ENV.fetch("OTHER_COUNT", 150))

SENTENCES = [
  "Deploy went out, watching the error rate now.",
  "Anyone else seeing the timeout on staging?",
  "I pushed a fix for that, should be green in a few minutes.",
  "Can someone review the migration before it goes out?",
  "Numbers from last week are in the doc, worth a read.",
  "That's a known issue, there's a ticket open for it.",
  "Rolling back, the p99 doubled after the last change.",
  "Confirmed fixed on my end, thanks for the quick turnaround.",
  "Standup moved to 10:30 today.",
  "The cache warmed up and latency dropped back to baseline.",
  "Good catch, that would have bitten us in production.",
  "I'll take a look after lunch and report back."
]

def body_for(index)
  "#{SENTENCES[index % SENTENCES.length]} (##{index})"
end

# Fill a room with `count` messages authored by its actual members, backdated so
# that pagination walks through a plausible timeline rather than a single burst.
def fill_room(room, count, label)
  members = room.users.limit(50).to_a
  if members.empty?
    puts "  #{label}: skipped, room has no members"
    return 0
  end

  base_time = count.minutes.ago
  created = 0

  elapsed = Benchmark.realtime do
    count.times do |i|
      room.messages.create!(
        body: body_for(i),
        creator: members[i % members.length],
        created_at: base_time + i.minutes
      )
      created += 1
    end
  end

  rate = created.positive? ? (created / elapsed).round(1) : 0
  puts "  #{label}: #{created} messages in #{elapsed.round(1)}s (#{rate}/s)"
  created
end

total = 0

hot_room = Room.find_by(id: HOT_ROOM_ID)
if hot_room
  puts "Hot room ##{hot_room.id} #{hot_room.name.inspect} " \
       "(#{hot_room.memberships.count} memberships)"
  total += fill_room(hot_room, HOT_COUNT, "hot")
else
  puts "Hot room ##{HOT_ROOM_ID} not found, skipping"
end

other = Room.where.not(id: HOT_ROOM_ID).order(:id).limit(OTHER_ROOMS)
puts "Filling #{other.size} additional rooms with #{OTHER_COUNT} messages each"
other.each do |room|
  total += fill_room(room, OTHER_COUNT, "room ##{room.id}")
end

puts "Done. Created #{total} messages. Message.count=#{Message.count}"
