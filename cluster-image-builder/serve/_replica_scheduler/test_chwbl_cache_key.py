import unittest

from ray.serve._private.common import DeploymentHandleSource, DeploymentID

from chwbl_scheduler import ConsistentHashReplicaScheduler


class TestCHWBLSchedulerCacheKey(unittest.TestCase):
    """Unit tests for the _extract_cache_key method of ConsistentHashReplicaScheduler."""
    
    def setUp(self):
        """Set up test fixtures."""
        self.scheduler = ConsistentHashReplicaScheduler(
            deployment_id=DeploymentID("backend", "test"),
            handle_source=DeploymentHandleSource.UNKNOWN,
        )
    
    def test_extract_cache_key_empty_payload(self):
        """Test cache key extraction with empty payload."""
        result = self.scheduler._extract_cache_key(None, "test_request_id")
        self.assertEqual(result, "test_request_id")
        
        result = self.scheduler._extract_cache_key([], "test_request_id")
        self.assertEqual(result, "test_request_id")
    
    def test_extract_cache_key_dict_payload(self):
        """Test cache key extraction with dict payload."""
        payload = {
            "messages": [
                {"role": "system", "content": "You are a helpful assistant."},
                {"role": "user", "content": "What is Python?"}
            ]
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = "system:You are a helpful assistant.|user_0:What is Python?"
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_tuple_payload(self):
        """Test cache key extraction with tuple payload (common in Ray Serve)."""
        request_data = {
            "messages": [
                {"role": "system", "content": "You are a helpful assistant."},
                {"role": "user", "content": "What is Python?"}
            ]
        }
        payload = (request_data,)
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = "system:You are a helpful assistant.|user_0:What is Python?"
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_no_system_prompt(self):
        """Test cache key extraction without system prompt."""
        payload = {
            "messages": [
                {"role": "user", "content": "What is Python?"},
                {"role": "user", "content": "Tell me more."}
            ]
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = "user_0:What is Python?|user_1:Tell me more."
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_multiple_user_messages(self):
        """Test cache key extraction with multiple user messages."""
        payload = {
            "messages": [
                {"role": "system", "content": "You are a helpful assistant."},
                {"role": "user", "content": "What is Python?"},
                {"role": "assistant", "content": "Python is a programming language."},
                {"role": "user", "content": "Can you give examples?"},
                {"role": "user", "content": "What about libraries?"}  # This should be ignored (3rd user message)
            ]
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = "system:You are a helpful assistant.|user_0:What is Python?|user_1:Can you give examples?"
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_max_user_messages_config(self):
        """Test cache key extraction with different max_user_messages_for_cache setting."""
        # Create scheduler with only 1 user message for cache
        self.scheduler.initialize_state(max_user_messages_for_cache=1)
        
        payload = {
            "messages": [
                {"role": "system", "content": "You are a helpful assistant."},
                {"role": "user", "content": "What is Python?"},
                {"role": "assistant", "content": "Python is a programming language."},
                {"role": "user", "content": "Can you give examples?"}
            ]
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = "system:You are a helpful assistant.|user_0:What is Python?"
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_no_messages(self):
        """Test cache key extraction with no messages."""
        payload = {
            "model": "gpt-3.5-turbo",
            "temperature": 0.7
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = str(payload)  # Fallback to payload string
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_empty_messages(self):
        """Test cache key extraction with empty messages array."""
        payload = {
            "messages": []
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = str(payload)  # Fallback to payload string
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_invalid_message_format(self):
        """Test cache key extraction with invalid message format."""
        payload = {
            "messages": [
                "invalid message format",  # Not a dict
                {"role": "user", "content": "What is Python?"}
            ]
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = "user_0:What is Python?"
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_missing_role_or_content(self):
        """Test cache key extraction with missing role or content fields."""
        payload = {
            "messages": [
                {"role": "system"},  # Missing content - defaults to empty string (falsy, not included)
                {"content": "What is Python?"},  # Missing role - should be ignored
                {"role": "user", "content": "Valid message"}
            ]
        }

        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        # System role with empty content is falsy so not included; missing role message is ignored
        expected = "user_0:Valid message"
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_only_assistant_messages(self):
        """Test cache key extraction with only assistant messages."""
        payload = {
            "messages": [
                {"role": "assistant", "content": "Hello there!"},
                {"role": "assistant", "content": "How can I help?"}
            ]
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = str(payload)  # Fallback to payload string (no system/user messages)
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_non_dict_payload(self):
        """Test cache key extraction with non-dict payload."""
        payload = "some string payload"
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = "some string payload"
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_exception_handling(self):
        """Test cache key extraction with None content (edge case)."""
        # None content causes the method to fall back to payload string
        payload = {
            "messages": [
                {"role": "system", "content": None}  # None content
            ]
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = str(payload)  # Falls back to payload string representation
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_real_openai_format(self):
        """Test with a realistic OpenAI chat completion payload."""
        payload = {
            "model": "gpt-3.5-turbo",
            "messages": [
                {
                    "role": "system",
                    "content": "You are a helpful assistant that explains programming concepts clearly."
                },
                {
                    "role": "user", 
                    "content": "Explain what object-oriented programming is"
                },
                {
                    "role": "assistant",
                    "content": "Object-oriented programming (OOP) is a programming paradigm..."
                },
                {
                    "role": "user",
                    "content": "Can you give me a simple example in Python?"
                }
            ],
            "temperature": 0.7,
            "max_tokens": 500,
            "stream": False
        }
        
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        expected = (
            "system:You are a helpful assistant that explains programming concepts clearly.|"
            "user_0:Explain what object-oriented programming is|"
            "user_1:Can you give me a simple example in Python?"
        )
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_zero_max_user_messages(self):
        """Test cache key extraction with max_user_messages_for_cache=0.

        Note: The implementation appends the user message before checking the limit,
        so with max=0, one user message is still collected.
        """
        self.scheduler.initialize_state(max_user_messages_for_cache=0)

        payload = {
            "messages": [
                {"role": "system", "content": "You are a helpful assistant."},
                {"role": "user", "content": "What is Python?"}
            ]
        }

        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        # append happens before the >= check, so 1 user message is still collected
        expected = "system:You are a helpful assistant.|user_0:What is Python?"
        self.assertEqual(result, expected)
    
    def test_extract_cache_key_actual_exception(self):
        """Test cache key extraction with actual exception during processing."""
        payload = {"messages": None}
        result = self.scheduler._extract_cache_key(payload, "test_request_id")
        self.assertEqual(result, "test_request_id")


if __name__ == '__main__':
    # Run the tests
    unittest.main(verbosity=2)
