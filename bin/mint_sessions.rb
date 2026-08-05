# Mints signed session cookies for the seeded performance users.
#
# Why this exists: sessions#create is rate limited to 10 requests per 3 minutes
# per IP. Establishing a few hundred sessions by logging in would take an hour
# and would measure bcrypt and the rate limiter rather than the browsing paths
# under test.
#
# The performance environment already seeds one Session row per user for exactly
# this reason. All that is missing is the *signed* cookie string the browser
# would hold, so this produces it using Rails' own cookie jar -- the same code
# path that runs in a real response. Nothing here reimplements the signing, and
# no salt, serializer or key is hardcoded; getting any of those subtly wrong
# would produce cookies that fail in ways that look like application bugs.
#
# Run via:
#   docker exec <perf-container> bin/rails runner /rails/tmp/mint_sessions.rb
#
# Prints JSON to stdout: [{"user_id":1,"email":"...","cookie":"..."}, ...]
#
# Tunables (environment):
#   SESSION_COUNT   how many sessions to mint (default 500)

require "json"

count = Integer(ENV.fetch("SESSION_COUNT", 500))

# env_config carries the action_dispatch.* keys (key generator, cookie salts,
# serializer, rotations) that the Cookies middleware normally injects. Merging it
# into a mock env gives a request whose signed cookie jar behaves exactly as it
# would in production.
env = Rack::MockRequest.env_for("/").merge(Rails.application.env_config)
request = ActionDispatch::Request.new(env)

sessions = Session.includes(:user).order(:id).limit(count)

payload = sessions.filter_map do |session|
  user = session.user
  next if user.nil? || !user.active?

  jar = ActionDispatch::Cookies::CookieJar.build(request, {})
  jar.signed[:session_token] = { value: session.token, httponly: true, same_site: :lax }

  { user_id: user.id, email: user.email_address, cookie: jar[:session_token] }
end

if payload.empty?
  warn "No sessions found. Is this the performance environment (RAILS_ENV=#{Rails.env})?"
  exit 1
end

warn "Minted #{payload.length} session cookies (RAILS_ENV=#{Rails.env})"
puts JSON.generate(payload)
