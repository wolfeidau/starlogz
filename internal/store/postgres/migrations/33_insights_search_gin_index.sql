-- starlogz:concurrent-index insights_search
CREATE INDEX CONCURRENTLY insights_search
    ON insights USING GIN (search_vector);
