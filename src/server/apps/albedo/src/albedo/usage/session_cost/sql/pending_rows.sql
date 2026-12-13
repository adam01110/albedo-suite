WITH after(session, id) AS (
  SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(@after)
)
SELECT p.session AS session!, p.profile, p.provider, p.model, p.input_tokens, p.cached_input_tokens, p.cache_creation_tokens, p.cache_write_5m_tokens, p.cache_write_1h_tokens, p.output_tokens, p.outcome, p.cost, COUNT(*) AS count!
FROM after a JOIN provider_requests p ON p.session = a.session AND p.id > a.id
GROUP BY p.session, p.profile, p.provider, p.model, p.input_tokens, p.cached_input_tokens, p.cache_creation_tokens, p.cache_write_5m_tokens, p.cache_write_1h_tokens, p.output_tokens, p.outcome, p.cost
