# frozen_string_literal: true

require "ipaddr"
require "json"
require "net/http"
require "openssl"
require "securerandom"
require "time"
require "timeout"
require "uri"

module SoonerEmail
  VERSION = "0.2.0"
  DEFAULT_BASE_URL = "https://api.sooner.dev"
  MAX_RESPONSE_BYTES = 4 * 1024 * 1024

  DEFAULT_MAX_RETRIES = 2
  DEFAULT_RETRY_BASE_DELAY = 0.5
  DEFAULT_RETRY_MAX_DELAY = 8.0
  DEFAULT_TOTAL_TIMEOUT = 60.0
  # A longer Retry-After is returned to the caller instead of waited out. The
  # error stays +retryable?+ and exposes +retry_after+.
  MAX_RETRY_AFTER = 10.0
  QUOTA_ERRORS = %w[daily_quota_exceeded monthly_quota_exceeded].freeze

  # Base class of every error the SDK raises. +name+ (also +code+) is the API's
  # Resend-compatible error name, or a transport code such as "network_error".
  # +status_code+ is nil when no response was received. +retryable?+ is true
  # when sending the same request again, with the same idempotency key, may
  # succeed. +idempotency_key+ is the key the call sent (yours, or the one the
  # SDK generated), or nil when none was sent.
  class Error < StandardError
    attr_reader :code, :status_code, :request_id, :idempotency_key

    def initialize(message, code:, status_code: nil, request_id: nil, retryable: false)
      @code = code
      @status_code = status_code
      @request_id = request_id
      @retryable = retryable
      super(message)
    end

    def name
      code
    end

    def retryable?
      @retryable
    end

    # Records the idempotency key the failed call sent.
    def with_idempotency_key(key) # :nodoc:
      @idempotency_key = key
      self
    end

    # Resend's error object shape.
    def to_h
      {name: code, message: message, statusCode: status_code}
    end
  end

  class APIError < Error
    attr_reader :status, :retry_after

    def self.transient?(status, name)
      return !QUOTA_ERRORS.include?(name) if status == 429
      return name == "concurrent_idempotent_requests" if status == 409
      status == 408 || status >= 500
    end

    def initialize(status:, code:, message:, retry_after: nil, request_id: nil, retryable: nil)
      @status = status
      @retry_after = retry_after
      retryable = self.class.transient?(status, code) if retryable.nil?
      super(message, code: code, status_code: status, request_id: request_id, retryable: retryable)
    end
  end

  # Request failures may leave a write outcome unknown. Retry a send with the
  # exact payload and the error's +idempotency_key+.
  class TransportError < Error
    def initialize(message, code: "invalid_response")
      super(message, code: code, retryable: %w[timeout_error network_error].include?(code))
    end
  end

  # A webhook failed signature, timestamp or payload checks.
  class WebhookVerificationError < Error
    def initialize(message)
      super(message, code: "webhook_verification_failed")
    end
  end

  # Retry-After in seconds, from delta seconds or an HTTP date.
  def self.parse_retry_after(value, now: Time.now)
    return nil if value.nil? || value.strip.empty?
    value = value.strip
    return Float(value) if value.match?(/\A\d+(\.\d+)?\z/)
    [Time.httpdate(value) - now, 0.0].max
  rescue ArgumentError
    nil
  end

  class Client
    attr_reader :emails, :webhooks

    # +timeout+ applies to each attempt and +total_timeout+ (default 60
    # seconds) to the whole call: no retry starts once it would end past it, and
    # retried attempts are cut short to fit it. Network errors, 429 and 5xx
    # responses are retried up to +max_retries+ times with exponential backoff
    # and full jitter, honoring Retry-After up to 10 seconds; a longer one is
    # raised at once, still retryable. Sends are retried only with an idempotency
    # key, which is generated when you don't pass one. Cancel and reschedule are
    # retried only when the API refused them before doing any work (429 or 409).
    def initialize(api_key, base_url: DEFAULT_BASE_URL, timeout: 30, max_retries: DEFAULT_MAX_RETRIES,
      retry_base_delay: DEFAULT_RETRY_BASE_DELAY, retry_max_delay: DEFAULT_RETRY_MAX_DELAY,
      total_timeout: DEFAULT_TOTAL_TIMEOUT)
      unless api_key.is_a?(String) && api_key.match?(/\Asn_[A-Za-z0-9_-]{16,200}\z/)
        raise ArgumentError, "A native sn_ project API key is required"
      end
      @base = URI.parse(base_url)
      unless valid_origin?(@base)
        raise ArgumentError, "Base URL must be an HTTPS origin or a loopback HTTP origin"
      end
      unless timeout.is_a?(Numeric) && timeout.finite? && timeout.positive?
        raise ArgumentError, "Timeout must be finite and positive"
      end
      unless total_timeout.is_a?(Numeric) && total_timeout.finite? && total_timeout.positive?
        raise ArgumentError, "total_timeout must be finite and positive"
      end
      unless max_retries.is_a?(Integer) && (0..10).cover?(max_retries)
        raise ArgumentError, "max_retries must be an integer between 0 and 10"
      end
      [retry_base_delay, retry_max_delay].each do |delay|
        unless delay.is_a?(Numeric) && delay.finite? && delay >= 0
          raise ArgumentError, "Retry delays must be finite and non-negative"
        end
      end
      @api_key = api_key.dup.freeze
      @timeout = timeout
      @total_timeout = total_timeout
      @clock = -> { Process.clock_gettime(Process::CLOCK_MONOTONIC) }
      @sleeper = ->(seconds) { sleep(seconds) }
      @max_retries = max_retries
      @retry_base_delay = retry_base_delay
      @retry_max_delay = retry_max_delay
      @emails = Emails.new(self)
      @webhooks = Webhooks.new
    rescue URI::InvalidURIError
      raise ArgumentError, "Invalid API origin"
    end

    def inspect
      "#<SoonerEmail::Client base_url=#{@base}>"
    end

    # Generated per call when retries are on, so a retry only replays the original result.
    def send_key(idempotency_key)
      return idempotency_key unless idempotency_key.nil? && @max_retries.positive?
      "sooner-sdk-#{SecureRandom.uuid}"
    end

    def request(method, path, body: nil, idempotency_key: nil)
      unless idempotency_key.nil?
        unless idempotency_key.is_a?(String) && idempotency_key.bytesize.between?(1, 256) &&
            !idempotency_key.strip.empty? && !idempotency_key.match?(/[\r\n]/)
          raise ArgumentError, "Idempotency key must contain 1 to 256 bytes without newlines and cannot be blank"
        end
        idempotency_key = idempotency_key.dup.freeze
      end
      # Keep the wire bytes stable even if the caller edits a batch during backoff.
      payload = JSON.generate(body).freeze unless body.nil?
      # Without a key, a POST or PATCH that may have reached the API is never repeated.
      replay_safe = method == "GET" || !idempotency_key.nil?
      deadline = @clock.call + @total_timeout
      timeout = [@timeout, @total_timeout].min
      attempt = 0
      begin
        perform(method, path, payload: payload, idempotency_key: idempotency_key, timeout: timeout)
      rescue Error => error
        error.with_idempotency_key(idempotency_key)
        raise if attempt >= @max_retries || !error.retryable?
        wait = nil
        if error.is_a?(APIError)
          raise unless replay_safe || [409, 429].include?(error.status)
          wait = SoonerEmail.parse_retry_after(error.retry_after)
          raise if wait && wait > MAX_RETRY_AFTER
        else
          raise unless replay_safe
        end
        wait ||= rand * [@retry_max_delay, @retry_base_delay * (2**attempt)].min
        # Leave room for the retry itself; otherwise hand the last error back now.
        raise if @clock.call + wait >= deadline
        @sleeper.call(wait)
        timeout = [@timeout, deadline - @clock.call].min
        raise unless timeout.positive?
        attempt += 1
        retry
      end
    end

    private def perform(method, path, payload:, idempotency_key:, timeout:)
      request = Net::HTTPGenericRequest.new(method, !payload.nil?, true, path)
      request["Authorization"] = "Bearer #{@api_key}"
      request["Accept"] = "application/json"
      request["User-Agent"] = "sooner-ruby/#{VERSION}"
      request["Idempotency-Key"] = idempotency_key if idempotency_key
      unless payload.nil?
        request["Content-Type"] = "application/json"
        request.body = payload
      end
      http = Net::HTTP.new(@base.hostname, @base.port, nil)
      http.use_ssl = @base.scheme == "https"
      http.open_timeout = timeout
      http.read_timeout = timeout
      http.write_timeout = timeout
      http.max_retries = 0
      data = +""
      response = nil

      Timeout.timeout(timeout) do
        http.start do
          http.request(request) do |received|
            response = received
            received.read_body do |chunk|
              data << chunk
              if data.bytesize > MAX_RESPONSE_BYTES
                raise TransportError, "API response exceeded 4 MiB; a write outcome may be unknown"
              end
            end
          end
        end
      end

      status = response.code.to_i
      unless (200...300).cover?(status)
        failure = begin
          JSON.parse(data)
        rescue JSON::ParserError
          {}
        end
        failure = {} unless failure.is_a?(Hash)
        raise APIError.new(
          status: status,
          code: failure["name"].is_a?(String) ? failure["name"].gsub(@api_key, "[redacted]") : "http_error",
          message: failure["message"].is_a?(String) ? failure["message"].gsub(@api_key, "[redacted]") : "Sooner returned HTTP #{status}",
          retry_after: response["Retry-After"]&.gsub(@api_key, "[redacted]"),
          request_id: (response["X-Request-Id"] || response["Request-Id"])&.gsub(@api_key, "[redacted]")
        )
      end
      result = JSON.parse(data)
      raise TransportError, "API response must be a JSON object" unless result.is_a?(Hash)
      result
    rescue JSON::ParserError
      raise TransportError, "Invalid API response; a write outcome may be unknown", cause: nil
    rescue Timeout::Error
      raise TransportError.new(uncertain("Request timed out", idempotency_key), code: "timeout_error"), cause: nil
    rescue IOError, SystemCallError, SocketError, EOFError, OpenSSL::SSL::SSLError
      raise TransportError.new(uncertain("Request failed", idempotency_key), code: "network_error"), cause: nil
    end

    private def uncertain(prefix, idempotency_key)
      if idempotency_key
        "#{prefix}; a write may have been accepted. Retry with the same payload and the error's idempotency_key."
      else
        "#{prefix}; a write may have been accepted. No idempotency key was sent, so check the outcome before retrying."
      end
    end

    private

    def valid_origin?(uri)
      return false unless uri.is_a?(URI::HTTP) && uri.host && !uri.userinfo &&
        !uri.query && !uri.fragment && ["", "/"].include?(uri.path)
      return true if uri.scheme == "https"
      return true if uri.hostname == "localhost"
      IPAddr.new(uri.hostname).loopback?
    rescue IPAddr::InvalidAddressError
      false
    end
  end

  class Emails
    def initialize(client)
      @client = client
    end

    def send(payload, idempotency_key: nil)
      require_payload(payload)
      @client.request("POST", "/emails", body: payload, idempotency_key: @client.send_key(idempotency_key))
    end

    def send_batch(payloads, idempotency_key: nil)
      unless payloads.is_a?(Array) && (1..100).cover?(payloads.length)
        raise ArgumentError, "Batch must contain 1 to 100 emails"
      end
      payloads.each do |payload|
        require_payload(payload)
        if ["attachments", "scheduled_at", "scheduledAt"].any? { |key| payload.key?(key) || payload.key?(key.to_sym) }
          raise ArgumentError, "Batch emails cannot include attachments or scheduled_at"
        end
      end
      @client.request("POST", "/emails/batch", body: payloads, idempotency_key: @client.send_key(idempotency_key))
    end

    def list(limit: nil, after: nil)
      query = {}
      unless limit.nil?
        raise ArgumentError, "Limit must be between 1 and 100" unless limit.is_a?(Integer) && (1..100).cover?(limit)
        query["limit"] = limit
      end
      unless after.nil?
        identifier(after)
        query["after"] = after
      end
      suffix = query.empty? ? "" : "?#{URI.encode_www_form(query)}"
      @client.request("GET", "/emails#{suffix}")
    end

    def get(id)
      @client.request("GET", "/emails/#{identifier(id)}")
    end

    def reschedule(id, scheduled_at:)
      unless scheduled_at.is_a?(String) && !scheduled_at.empty?
        raise ArgumentError, "Scheduled time is required"
      end
      @client.request("PATCH", "/emails/#{identifier(id)}", body: {scheduled_at: scheduled_at})
    end

    def cancel(id)
      @client.request("POST", "/emails/#{identifier(id)}/cancel")
    end

    private

    def identifier(id)
      unless id.is_a?(String) && id.match?(/\A[A-Za-z0-9][A-Za-z0-9_-]{0,127}\z/)
        raise ArgumentError, "Invalid email identifier"
      end
      id
    end

    def require_payload(payload)
      raise ArgumentError, "Email payload must be a Hash" unless payload.is_a?(Hash)
    end
  end

  # A verified webhook event. +data+ is a Hash with string keys; its fields
  # depend on +type+ (see EVENT_TYPES and the webhook event reference).
  WebhookEvent = Struct.new(:type, :created_at, :data, keyword_init: true) do
    def email?
      type.start_with?("email.")
    end

    def contact?
      type.start_with?("contact.")
    end

    def domain?
      type.start_with?("domain.")
    end
  end

  # Verifies Svix-compatible webhook signatures with the standard library.
  class Webhooks
    TOLERANCE = 5 * 60
    EVENT_TYPES = %w[
      email.sent email.delivered email.delivery_delayed email.bounced email.complained email.opened
      email.clicked email.failed email.scheduled email.canceled email.suppressed email.received
      contact.created contact.updated contact.deleted domain.verified domain.failed
    ].freeze

    # Verify a webhook request and return a WebhookEvent. +payload+ must be the
    # raw request body. +headers+ is any Hash-like object (case-insensitive
    # lookup; Rack-style HTTP_SVIX_ID keys work too). +secret+ is the
    # endpoint's whsec_ signing secret. Raises WebhookVerificationError.
    def self.verify(payload, headers, secret, tolerance: TOLERANCE, now: Time.now)
      raise WebhookVerificationError, "Pass the raw request body as a String" unless payload.is_a?(String)
      raise WebhookVerificationError, "Missing webhook headers" unless headers.respond_to?(:each)
      id = header(headers, "svix-id", "webhook-id")
      timestamp = header(headers, "svix-timestamp", "webhook-timestamp")
      signatures = header(headers, "svix-signature", "webhook-signature")
      unless id && timestamp && signatures
        raise WebhookVerificationError, "Missing svix-id, svix-timestamp or svix-signature header"
      end
      raise WebhookVerificationError, "Invalid webhook timestamp" unless timestamp.match?(/\A\d{1,15}\z/)
      sent_at = timestamp.to_i
      current = now.to_i
      raise WebhookVerificationError, "Webhook timestamp is too old" if current - sent_at > tolerance
      raise WebhookVerificationError, "Webhook timestamp is in the future" if sent_at - current > tolerance
      key = decode(secret.is_a?(String) ? secret.delete_prefix("whsec_") : nil)
      raise WebhookVerificationError, "The webhook signing secret is not valid base64" if key.nil? || key.empty?
      body = payload.b
      # Hash the prefix and body separately to avoid a second body-sized string.
      mac = OpenSSL::HMAC.new(key, "SHA256")
      mac.update("#{id}.#{timestamp}.".b)
      expected = mac.update(body).digest
      valid = false
      signatures.split(" ").each do |entry|
        version, value = entry.split(",", 2)
        next unless version == "v1" && value
        candidate = decode(value)
        if candidate && candidate.bytesize == expected.bytesize &&
            OpenSSL.fixed_length_secure_compare(candidate, expected)
          valid = true
        end
      end
      raise WebhookVerificationError, "No matching webhook signature" unless valid
      event = begin
        JSON.parse(body.force_encoding(Encoding::UTF_8))
      rescue JSON::ParserError
        raise WebhookVerificationError, "Webhook payload is not valid JSON"
      end
      unless event.is_a?(Hash) && event["type"].is_a?(String) && event["data"].is_a?(Hash)
        raise WebhookVerificationError, "Webhook payload is not a Sooner event"
      end
      WebhookEvent.new(type: event["type"], created_at: event["created_at"], data: event["data"])
    end

    def verify(payload, headers, secret, **options)
      self.class.verify(payload, headers, secret, **options)
    end

    def self.header(headers, *names)
      names.each do |name|
        rack = "HTTP_#{name.upcase.tr("-", "_")}"
        headers.each do |key, value|
          next unless key.to_s.casecmp?(name) || key.to_s == rack
          value = value.first if value.is_a?(Array)
          return value if value.is_a?(String) && !value.empty?
        end
      end
      nil
    end
    private_class_method :header

    def self.decode(value)
      return nil unless value.is_a?(String)
      value.unpack1("m0")
    rescue ArgumentError
      nil
    end
    private_class_method :decode
  end
end
