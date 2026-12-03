from fastapi import APIRouter

router = APIRouter()

class Payload:
    id: str

@router.post('/partial', response_model=Payload)
def partial(payload: Payload) -> Payload:
    return payload
