# frozen_string_literal: true

require "socket"
require "minitest/autorun"
require "sooner_email"

class TestRetries < Minitest::Test
  KEY = "sn_abcdefghijklmnop"
  FAST = {retry_base_delay: 0.001, retry_max_delay: 0.002}.freeze

  # Each response is [status, body, headers] or :hang_up.
  def server(*responses)
    listener = TCPServer.new("127.0.0.1", 0)
    requests = Queue.new
    worker = Thread.new do
      index = 0
      loop do
        socket = listener.accept
        begin
          method, path = socket.gets.split(" ")
          headers = {}
          while (line = socket.gets) && line != "\r\n"
            name, value = line.split(":", 2)
            headers[name.downcase] = value.strip
          end
          data = socket.read(headers.fetch("content-length", "0").to_i)
          requests << {method: method, path: path, data: data, key: headers["idempotency-key"], at: Process.clock_gettime(Process::CLOCK_MONOTONIC)}
          response = responses[[index, responses.length - 1].min]
          index += 1
          next if response == :hang_up
          status, body, extra = response
          socket.write("HTTP/1.1 #{status} Test\r\nContent-Length: #{body.bytesize}\r\nConnection: close\r\n")
          (extra || {}).each { |name, value| socket.write("#{name}: #{value}\r\n") }
          socket.write("\r\n#{body}")
        ensure
          socket.close
        end
      end
    rescue IOError, Errno::EBADF, Errno::EPIPE
      nil
    end
    yield "http://127.0.0.1:#{listener.addr[1]}", requests
  ensure
    listener&.close
    worker&.kill
    worker&.join
  end

  def drain(queue)
    Array.new(queue.length) { queue.pop }
  end

  def test_retry_after_is_honored_with_one_generated_key
    server([429, '{"name":"rate_limit_exceeded","message":"Slow"}', {"Retry-After" => "1"}], [200, '{"id":"email1"}']) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
      assert_equal "email1", client.emails.send({to: "a@example.com"}).fetch("id")
      first, second = drain(requests)
      assert_operator second[:at] - first[:at], :>=, 0.95
      assert_match(/\Asooner-sdk-[0-9a-f-]{36}\z/, first[:key])
      assert_equal first[:key], second[:key]
    end
  end

  def test_server_errors_and_disconnects_retry_with_caller_key
    server([500, '{"name":"internal_server_error","message":"Boom"}'], :hang_up, [200, '{"data":[{"id":"email1"}]}']) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
      client.emails.send_batch([{to: "a@example.com"}], idempotency_key: "batch-7")
      assert_equal ["batch-7"] * 3, drain(requests).map { |request| request[:key] }
    end
  end

  def test_batch_retry_keeps_original_payload_and_key
    server([503, "{}"], [200, '{"data":[]}']) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
      batch = [{to: "first@example.test"}]
      key = +"batch-1"
      client.instance_variable_set(:@sleeper, lambda do |_seconds|
        batch.first[:to] = "second@example.test"
        key.replace("batch-2")
      end)
      client.emails.send_batch(batch, idempotency_key: key)
      first, second = drain(requests)
      assert_equal '[{"to":"first@example.test"}]', first[:data]
      assert_equal first[:data], second[:data]
      assert_equal "batch-1", second[:key]
    end
  end

  def test_delayed_wakeup_does_not_start_another_write
    server([503, "{}", {"Retry-After" => "1"}]) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, total_timeout: 2)
      now = 0
      client.instance_variable_set(:@clock, -> { now })
      client.instance_variable_set(:@sleeper, ->(_seconds) { now = 3 })
      error = assert_raises(SoonerEmail::APIError) { client.emails.send({to: "first@example.test"}) }
      assert_equal 503, error.status
      assert_equal 1, requests.length
    end
  end

  def test_invalid_keys_are_never_replayed_as_unkeyed_writes
    server([200, "{}"]) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin)
      [false, "   "].each do |key|
        assert_raises(ArgumentError) { client.emails.send({}, idempotency_key: key) }
      end
      assert_empty requests
    end
  end

  def test_client_and_quota_errors_are_not_retried
    [[422, "validation_error"], [403, "invalid_api_key"], [429, "monthly_quota_exceeded"], [409, "invalid_idempotent_request"]].each do |status, name|
      server([status, JSON.generate({name: name, message: "No"}), {"Retry-After" => "1"}]) do |origin, requests|
        client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
        error = assert_raises(SoonerEmail::APIError) { client.emails.send({to: "a@example.com"}) }
        assert_equal name, error.name
        refute error.retryable?
        assert_equal 1, requests.length
      end
    end
  end

  def test_gives_up_after_max_retries
    server([503, '{"name":"internal_server_error","message":"Busy"}', {"X-Request-Id" => "req_9"}]) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, max_retries: 3, **FAST)
      error = assert_raises(SoonerEmail::APIError) { client.emails.get("email1") }
      assert error.retryable?
      assert_equal "req_9", error.request_id
      assert_equal 4, requests.length
    end
  end

  def test_cancel_only_retries_refused_requests
    [[500, '{"name":"internal_server_error","message":"Boom"}'], :hang_up].each do |failure|
      server(failure, [200, '{"object":"email","id":"email1"}']) do |origin, requests|
        client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
        assert_raises(SoonerEmail::Error) { client.emails.cancel("email1") }
        assert_equal 1, requests.length
      end
    end
    server([429, '{"name":"rate_limit_exceeded","message":"Slow"}', {"Retry-After" => "0"}], [200, '{"object":"email","id":"email1"}']) do |origin, requests|
      SoonerEmail::Client.new(KEY, base_url: origin, **FAST).emails.cancel("email1")
      assert_equal 2, requests.length
    end
  end

  def test_long_retry_after_is_returned
    server([429, '{"name":"rate_limit_exceeded","message":"Slow"}', {"Retry-After" => "3600"}]) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
      error = assert_raises(SoonerEmail::APIError) { client.emails.get("email1") }
      assert_equal "3600", error.retry_after
      assert_equal 1, requests.length
    end
  end

  def test_errors_carry_the_idempotency_key_sent
    server([503, '{"name":"internal_server_error","message":"Busy"}']) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
      error = assert_raises(SoonerEmail::APIError) { client.emails.send({to: "a@example.com"}) }
      sent = drain(requests).map { |request| request[:key] }
      assert_equal 3, sent.length
      assert_match(/\Asooner-sdk-[0-9a-f-]{36}\z/, error.idempotency_key)
      assert_equal sent.first, error.idempotency_key
      assert error.retryable?
    end
    server(:hang_up) do |origin, _requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
      error = assert_raises(SoonerEmail::TransportError) { client.emails.send({to: "a@example.com"}, idempotency_key: "order-9") }
      assert_equal "order-9", error.idempotency_key
      assert_includes error.message, "idempotency_key"
      client = SoonerEmail::Client.new(KEY, base_url: origin, max_retries: 0)
      error = assert_raises(SoonerEmail::TransportError) { client.emails.send({to: "a@example.com"}) }
      assert_nil error.idempotency_key
      assert_includes error.message, "No idempotency key was sent"
    end
  end

  def test_retry_after_above_ten_seconds_is_returned_retryable
    server([429, '{"name":"rate_limit_exceeded","message":"Slow"}', {"Retry-After" => "11"}]) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, **FAST)
      started = Process.clock_gettime(Process::CLOCK_MONOTONIC)
      error = assert_raises(SoonerEmail::APIError) { client.emails.send({to: "a@example.com"}) }
      assert error.retryable?
      assert_equal "11", error.retry_after
      refute_nil error.idempotency_key
      assert_equal 1, requests.length
      assert_operator Process.clock_gettime(Process::CLOCK_MONOTONIC) - started, :<, 1
    end
  end

  def test_total_timeout_bounds_retries
    server([503, '{"name":"internal_server_error","message":"Busy"}', {"Retry-After" => "4"}]) do |origin, requests|
      client = SoonerEmail::Client.new(KEY, base_url: origin, max_retries: 10, total_timeout: 10)
      now = 0.0
      waits = []
      client.instance_variable_set(:@clock, -> { now })
      client.instance_variable_set(:@sleeper, ->(seconds) { waits << seconds; now += seconds })
      error = assert_raises(SoonerEmail::APIError) { client.emails.get("email1") }
      assert error.retryable?
      assert_equal [4.0, 4.0], waits
      assert_equal 3, requests.length
    end
    assert_raises(ArgumentError) { SoonerEmail::Client.new(KEY, total_timeout: 0) }
  end

  def test_parse_retry_after_and_option_validation
    assert_equal 2.0, SoonerEmail.parse_retry_after("2")
    assert_in_delta 6.0, SoonerEmail.parse_retry_after(Time.at(10).httpdate, now: Time.at(4))
    assert_nil SoonerEmail.parse_retry_after("soon")
    assert_raises(ArgumentError) { SoonerEmail::Client.new(KEY, max_retries: -1) }
    assert_raises(ArgumentError) { SoonerEmail::Client.new(KEY, retry_base_delay: Float::NAN) }
  end
end
